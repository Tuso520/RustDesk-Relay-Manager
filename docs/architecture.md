# 系统架构（RustDesk Relay Manager v1.0）

## 1. 总体结构

```
官方客户端 A（主控）                          官方客户端 B（被控）
        │  PunchHoleRequest / RelayResponse        ▲ PunchHole / FetchLocalAddr
        ▼                                           │ PunchHoleSent / LocalAddr
                  ┌──────────────────────────────────────────┐
                  │  hbbs 1.1.16 + overlay/relay_hook.rs     │   ← 仅 2 个调用点 + 1 个新文件
                  │  （Rust Hook：异步 HTTP、熔断、白名单校验）  │
                  └────────────────────┬─────────────────────┘
                                       │ 本地 HTTP API v1（127.0.0.1:18080，≤30ms 超时）
                                       ▼
                  ┌──────────────────────────────────────────┐
                  │  relay-manager（Go 单二进制，Web 内嵌）      │
                  │  node / config / health / geoip /         │
                  │  scheduler / logging / metrics / auth / api│
                  └────────────────────┬─────────────────────┘
                                       │ TCP 探测（健康检查）
        ┌──────────────┬───────────────┼───────────────┬──────────────┐
        ▼              ▼               ▼               ▼              ▼
   新加坡 hbbr    马来西亚 hbbr     泰国 hbbr       越南 hbbr       其他（官方原版镜像，不部署外挂）

远程桌面数据：客户端 A ◀──P2P（优先）或直连官方 hbbr──▶ 客户端 B
外挂只决定“协商时返回哪个中继地址”，永不接触、不转发、不解析任何远程桌面流量。
```

## 2. 组件职责边界

| 组件 | 职责 | 明确不做 |
|---|---|---|
| **official hbbs**（上游依赖） | 注册、在线状态、P2P 协商、密钥/签名、数据库、官方中继列表与健康探测、官方轮询降级 | 被补丁修改的只有 2 行调用点 |
| **Rust Hook** `overlay/relay_hook.rs` | 取 (pa,pb) → 调外挂 → 校验 api_version/JSON/地址白名单 → 超时/失败/熔断/有界并发 → 降级；限流日志与计数 | 不做 GeoIP、节点管理、健康检测、调度算法；不读配置、不持密钥 |
| **Go Relay Manager** `manager/` | 节点管理、GeoIP、健康检测、加权调度与规则、配置热更新、日志、统计、认证、Web 管理、版本化 API | 不转发流量；不持有 hbbs 私钥；不修改 hbbs 运行态 |
| **Overlay Tooling** `overlay/inject.py` / `verify.py` / `compatibility.json` / `patches/` | 校验官方版本/commit/哈希 → Git Patch 或锚点注入 → 逐行审计白名单与官方函数 | 不用行号、不整文件覆盖、不自动接受未验证版本 |
| **Upstream Adapter** `scripts/check-update.py` / `fetch-upstream.sh` / `build.sh` / `upgrade.sh` / `rollback.sh` | 发现新版本 → 拉取固定 tag → 注入/审计/测试/构建 → 候选镜像 → 确认部署 → 回滚 | 不直接使用 master；不绕过测试；不自动覆盖生产 |
| **Ops** `manage.sh` + `scripts/*` + `deploy/*` | 安装、迁移、启停、备份恢复、升降级、启停 Hook、卸载 | 不删除官方旧容器、不删除既有密钥/数据（除非显式双确认 purge） |

## 3. Go 外挂模块划分（`manager/internal/`）

| 包 | 关键内容 |
|---|---|
| `config` | 强类型 YAML（`KnownFields` 严格解析、未知字段报错）、`Normalize/Validate`、`Migrate`（v0→v1）、`Store`（`atomic.Pointer` 快照、1s 文件轮询、原子写、乐观并发 `revision` 冲突检测、损坏文件可修复）。 |
| `node` | 节点模型、地址规范化（`host[:port]`、IPv6 方括号、默认端口 21117）、默认值（enabled=true, weight=100, priority=10）、严格校验、YAML 未知字段拒绝。 |
| `geoip` | MMDB 读取（maxminddb-golang v1）、IPv4-mapped IPv6 规范化、私网/回环/链路本地/组播不查询、LRU+TTL 缓存（容量上限）、CIDR overrides（最长前缀优先）、下载更新（`${RRM_GEOIP_LICENSE_KEY}` 环境变量替换、gzip 自动解压、大小上限、MMDB 结构与试查询校验、SHA256 比对、`.bak` 备份、原子替换、失败保留旧库、3s 周期 Sync 感知磁盘替换）。 |
| `health` | 每节点 DNS 解析 + TCP 建连探测；解析结果**钉住 IP 再拨号**（防 DNS rebinding）；默认拒绝链路本地/组播/未指定地址，可配置 `deny_cidrs`；状态机 `Unknown→Online/Degraded/Offline` 带失败/恢复阈值与延迟降级；并发信号量；周期 overlapping 跳过；写时复制快照（读路径无锁）。 |
| `scheduler` | 纯函数式评分引擎：区域代价（矩阵→通配行→同国→同洲→默认）、综合腿 `0.6·max+0.4·avg`、健康代价（状态基值+延迟惩罚+稳定性惩罚）、配置代价 `100-weight`、加权归一、force/prefer 规则、默认节点策略、备用节点层级、确定性 tie-break（总分→默认节点→priority→weight→ID）。 |
| `logging` | JSON 结构化日志、级别过滤；文件轮转（单文件上限+总量上限+保留天数）；`Write` 永不向上返回错误；IP 脱敏（v4 /24、v6 /48）；高频日志按 key 限流并折叠计数；有界内存环形缓冲（500 条）供 `/api/v1/logs`；stdout + 文件双写。 |
| `metrics` | 原子/互斥计数器：请求总数、成功/降级及原因、节点被选次数、1024 样本延迟环（P50/P95/P99/Avg/Max）、API 计数。 |
| `auth` | bcrypt（cost 11）密码哈希；密码策略（≥10 位）；内存会话（256 上限、过期清理、密码修改即全量失效）；每会话 CSRF 令牌；按 IP 登录失败锁定（5 次/5 分钟 → 锁 5 分钟）；随机强密码生成。 |
| `app` | 组装与生命周期；`SelectForIPs` / `Simulate`；节点视图；状态聚合（含进程 RSS/CPU 自述）；启动密码引导（`RRM_ADMIN_PASSWORD` 仅首次无哈希时生效，否则忽略；无任何凭据时生成并仅打印一次）。 |
| `api` | `ServeMux` 方法+路径路由；`hookGuard`（来源限制 + 可选常量时间令牌）；`adminGuard`（会话 + 变更请求 CSRF + Origin 同源校验）；登录失败限流；请求体大小限制（select 4KB / admin 1MB）；安全响应头与严格 CSP；静态资源内嵌服务；显式 405 处理。 |
| `web` | `embed` 静态管理页面（`index.html`、`app.js`、`style.css`、`favicon.svg`），无任何外部 CDN/字体/框架。 |
| `procstats` | 平台文件（linux/darwin/other）读取 `getrusage` 自报 RSS 与累计 CPU 时间，供 `/api/v1/status` 与性能测试使用。 |

## 4. 一次调度请求的完整时序

1. 客户端 A 发 `PunchHoleRequest{id:B}`；hbbs 处理任务内先调用官方 `get_relay_server(pa, pb)` 得到 `official_relay`（轮询结果）。
2. Hook：`RRM_HOOK_ENABLED` 关闭 → 直接返回 `official_relay`；熔断打开 → 立即返回官方值；并发已满（`try_acquire` 失败）→ 立即返回官方值。
3. Hook 以 `tokio::time::timeout(timeout≤50ms)` 发起 `POST /api/v1/relay/select`，JSON `{source_ip, target_ip, request_id}`，可选 `X-RRM-Token`；全局 `reqwest::Client`（`no_proxy`、连接池、`pool_max_idle_per_host=max_inflight`）。
4. Manager：单次请求内取一次 `cfg := store.Current()` 与 `hs := health.Snapshot()`（写时复制快照）→ 两个 IP 各查一次 GeoIP（override→非公网→缓存→MMDB）→ 组装快照（节点状态+矩阵+权重+规则）→ 纯函数评分 → 记录统计与 debug 日志（IP 脱敏，降级原因限流 WARN）。
5. 响应 `{api_version:"1", status:"ok", node_id, relay, reason}` 或 `{status:"fallback", reason}`。
6. Hook 校验：`api_version=="1"`、JSON 合法、`status=="ok"` 时 `relay` 经规范化后必须命中官方 `relay_servers0`（或 `local_ip`）白名单；命中则返回该地址并清零失败计数；`fallback` 视为正常应答（不打开熔断）返回官方值；超时/网络错/非法数据 → 记录失败（达阈值开熔断，指数退避冷却）并返回官方值。
7. hbbs 将最终 `relay_server` 放入 `PunchHole/FetchLocalAddr` 发往 B；B 原样回传；hbbs 把同一值放进 `PunchHoleResponse` 给 A。两端中继一致由官方协议保证（本外挂无会话缓存）。

**池化与容量上限**：Hook 并发 `max_inflight`（默认 64）→ 每主机连接池 64、空闲 60s；Manager 侧探测并发 `max_concurrency`（默认 16，上限 256）；GeoIP 缓存 `cache_size`（默认 4096）；内存日志 500 条；限流表 512 key；会话 256；登录尝试表 1024；请求体 4KB/1MB；响应体读取 2KB 硬截断。

## 5. 配置模型与热更新

- 单一 `config/config.yaml`（`version: 1`）；`Parse` 严格解码 + 默认值 + 校验；`Store.Update` 在写锁内：`poll()` 吸收外部有效修改 → 比对 `revision`（sha256 前 16 位起）→ 深拷贝修改 → 校验 → 序列化后**回读校验** → 临时文件 + fsync + rename（保留原文件权限）→ 切换 `atomic.Pointer` → 回调通知。
- 并发覆盖防护：外部合法编辑被 watcher（1s）或写前 `poll()` 先吸收并推进 revision，携带旧 revision 的 API 写请求得到 **409 conflict**；外部写入**非法**内容时 revision 不推进（保留上一有效配置并记录 `last_reload_error`），管理员可通过 API 写回合法配置修复文件（配置校验保证不会写出半截文件）。
- 热生效范围：节点/矩阵/权重/规则（每次请求实时读取）、健康检测参数与周期（每个循环读取）、GeoIP 路径/缓存/overrides（3s Sync + 变更回调立即 Sync）、日志级别/脱敏/轮转（`Reconfigure`）、会话 TTL；`server.listen` 变更仅记录告警，需重启进程生效。
- `SIGHUP` 强制重载；启动 `-check-config` 可预检。

## 6. 故障降级（Fail-open）矩阵

| 场景 | 行为 | 证据 |
|---|---|---|
| 首选中继离线 | 状态机 3 次失败（默认 15s+探测）→ Offline，排除出新会话；恢复 2 次成功 → Online | 单测 `TestTransitionDebounce`、故障测试 `TestRelayOutageAndRecovery`（1s 周期实测 1.9s/2.0s） |
| 全部节点离线 | Manager 返回 `200 {"status":"fallback","reason":"no_available_node"}`；Hook 回退官方轮询（官方每 3s TCP 探测 prune 子集） | 故障测试 `TestAllRelaysOfflineReturnsFallback`、协议测试 `mock-fallback-status` |
| 外挂退出 / 端口关闭 | 连接拒绝 → 立即官方值；不重试不阻塞 | 协议测试 `mock-connection-refused`、`real-manager-down-falls-back-official` |
| 外挂超时 | `tokio::time::timeout(30ms)` 到点即返回官方值；总协商实测 ~32ms（含两次回环交互） | 协议测试 `mock-slow-timeout` |
| 外挂返回非法 JSON / 非 200 / 错 api_version | 视为失败并返回官方值，连续失败触发熔断 | 协议测试 `mock-invalid-json`、`mock-http-500` |
| 外挂返回非白名单中继 | 拒绝（不计为成功），返回官方值 | 协议测试 `mock-untrusted-relay-rejected`、单测 `rejects_untrusted_relay` |
| 外挂配置损坏 | 保留上一有效配置；非法 API 写入 400 且 revision 不变 | 集成测试步骤 6/7、配置单测 |
| GeoIP 库缺失/损坏 | `available=false` + `last_error`；查询返回未知；调度走默认策略（双方未知→`default_node`；单侧未知→`best_effort`） | 单测 `TestMissingAndCorruptDatabase`、故障测试 `TestGeoIPCorruptDatabaseKeepsServing` |
| GeoIP 更新失败 | 下载/校验/加载任一步失败保留旧库与 `.bak` | 单测 `TestUpdateValidatesBeforeReplacing` |
| 日志文件不可写 | 丢弃并计数，stdout 与调度不受影响 | 单测 `TestLoggerNeverBlocksOnBadFile`、故障测试 `TestLogSinkFailureDoesNotAffectScheduling` |
| 官方版本不兼容 | `inject.py` 哈希/提交/锚点检查失败即退出并回滚；`verify.py` 审计失败阻止构建；CI 阻断 | overlay 单测 8 项 |
| 升级失败 | 候选阶段失败不触碰生产；切换后健康检查失败自动回滚 | `scripts/upgrade.sh` |
| 降级时官方备用清单与节点状态差异 | 官方备用清单 = 管理员 `-r/--relay-servers` 全量授权列表，由官方 `check_relay_servers` 每 3s 剔除不可达项；**已知离线/撤销节点在降级期间可能被官方轮询选中**，这是 Fail-open 的明确取舍：日志记录降级原因（`rrm hook: ... falling back to official relay selection`），恢复后自动回到智能调度；禁止节点请同时从 `RELAY_SERVERS` 移除或使用 `disable-hook` 前先更新 `.env` | 文档显式说明 + 协议测试 |

## 7. 安全设计

- 调度接口与官方私钥隔离：外挂不读取 `id_ed25519`；`build/versions.json` 仅含公钥元数据（不含密钥）；容器内只读根文件系统、`cap_drop: ALL`、`no-new-privileges`、非 root UID。
- 调度接口访问控制：默认仅回环；`allowed_sources` 显式放开时仍要求与 hbbs 共享 `RRM_HOOK_TOKEN`（常量时间比较，`X-RRM-Token` 或 `Authorization: Bearer`）；`listen` 校验拒绝公网 IP。
- 管理面：无固定默认密码；bcrypt 哈希；会话 Cookie `HttpOnly + SameSite=Strict + Secure(HTTPS)`；所有变更请求校验会话绑定 CSRF 与 Origin；登录失败限流；密码修改轮换会话；配置/日志接口不返回哈希与令牌；CSP 禁止内联脚本与外域资源；未知字段拒绝。
- SSRF / DNS rebinding：探测只针对管理员登记的节点地址；解析一次 → 过滤策略（拒绝链路本地/组播/未指定/deny_cidrs，默认不允许 169.254.169.254）→ 直接拨号解析出的 IP；节点 CRUD 仅管理员可调。
- 所有返回给 hbbs 的中继地址必须属于官方 `relay_servers0` 白名单（或 `local_ip`），防止被篡改的应答把客户端引向任意地址。
- 依赖最小化：Go 直接依赖 `yaml.v3`、`maxminddb-golang`、`x/crypto`（测试另用 `mmdbwriter`）；Rust 仅复用 hbbs 既有依赖（`reqwest`、`serde_json`、`tokio`），**未新增任何 crate**。

## 8. 部署拓扑与数据布局

```
主机（统一 ID 服务器 rust.mq1.cn）
├─ docker compose -p rrm（deploy/docker-compose.yml，host 网络，两容器均非 root）
│   ├─ rrm-manager（127.0.0.1:18080；/etc/rrm/config.yaml 读写；/var/lib/rrm 持久化）
│   └─ rrm-hbbs（官方 1.1.16 + overlay；21115/21116+udp/21118；/data 挂载）
├─ config/config.yaml    主配置（600，含 bcrypt 哈希）
├─ .env                  镜像 tag、令牌、Relay 列表（600）
├─ data/hbbs/            id_ed25519(.pub)、db_v2.sqlite3（沿用官方/迁移保留）
├─ data/manager/         GeoIP mmdb、logs/、versions.json
└─ backups/              本地备份（600）

各地区中继主机（新加坡/马来西亚/泰国/越南/美国/阿曼…）
└─ docker compose -f deploy/docker-compose.hbbr.yml（官方 rustdesk/rustdesk-server:1.1.16，仅 hbbr，21117/21119）
```

- 高可用边界：hbbs 为单实例（需求明确不做 ID 服务器集群）；中继多地区冗余；外挂无状态（重启即恢复，GeoIP/日志/配置在卷内）。
- 扩展接口（第一版不实现）：节点模型与 `/status` 预留 `selected_count`、延迟指标；`scheduler` 快照结构可扩展带宽/连接数代价；`geoip` 抽象可接入 ASN 库；`health` 可插入协议级探针。

## 9. 设计取舍记录

| 决策 | 理由 |
|---|---|
| 不在 Go 侧做会话缓存 | 官方协议已把单次选择结果同时送达双方；缓存反而引入“两侧不一致”风险（违反 §11.5） |
| Hook 放在调用点而非改造 `get_relay_server` 为 async | 保持官方函数原样（最易审计与回退），调用点本身都在异步任务上下文 |
| 用官方 `relay_servers0` 作为信任根 | 独立于外挂存在；外挂被停用/卸载后降级清单仍有效 |
| 调度健康检测不依赖官方 3s 探测 | 官方探测无延迟/连续失败/降级语义，且其写回的 `relay_servers` 仅用于官方降级 |
| 规则引擎极简（force/prefer） | 满足“匹配自定义路由规则”，可解释、可测试，不做策略语言 |
| 管理端使用服务端会话 + CSRF，不引入 JWT/用户体系 | 需求禁止复杂权限系统；单管理员足够 |
| 配置文件含 `admin.password_hash` | 单一 YAML 配置源；API 永不返回该字段；支持 `RRM_ADMIN_PASSWORD` 仅首次引导 |
