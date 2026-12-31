# RustDesk Relay Manager（RRM）

> **官方 RustDesk Server OSS 的独立智能中继调度外挂** —— 不改官方客户端、不改官方 hbbr、不改协议/认证/数据库；官方 hbbs 仅 2 处调用点 + 1 个新文件（+22/−2 行）即可把“轮询中继”升级为“基于双端位置、健康状态与权重的智能调度”，外挂故障时自动、即时回退官方原生调度。

```
官方客户端 A ──┐                                           ┌── 新加坡 hbbr（官方原版）
               ├─▶ 官方 hbbs 1.1.16 + Rust Hook（最小补丁）─┤
官方客户端 B ──┘              │ 本地 HTTP API v1（≤30ms）    ├── 马来西亚 hbbr（官方原版）
                              ▼                            └── 其他地区 hbbr（官方原版）
                 Go Relay Manager（单二进制 + 内嵌 Web 管理）
                 · 节点管理 · GeoIP · 健康检测 · 加权调度 · 热更新 · 日志 · 监控
```

远程桌面流量始终走官方 P2P 或官方 hbbr，**外挂不接触、不转发任何数据**。

## 特性

- **多中继管理**：节点增删改查、启用/禁用、默认/备用、权重/优先级、维护模式、手动检测、YAML/Web 导入导出、1 秒级热更新。
- **GeoIP**：本地 MMDB（GeoLite2/DB-IP 兼容）、IPv4/IPv6/v4-mapped 规范化、LRU+TTL 缓存、CIDR overrides、校验后原子替换的自动/手动更新、缺失时默认策略。
- **健康检测**：DNS + TCP 建连（解析后钉 IP 防 DNS rebinding，默认拒绝链路本地/组播）、连续阈值防抖（Online/Degraded/Offline/Disabled/Maintenance/Unknown）、并行有界探测。
- **智能调度**：`综合代价 = 区域网络代价×70% + 健康代价×20% + 节点配置代价×10%`，区域代价矩阵 + 同国/同洲/默认降级 + 通配行，force/prefer 自定义规则，备用节点层级，确定性 tie-break，**一次会话只算一次** 由官方协议保证两端一致。
- **故障降级（Fail-open）**：超时（默认 30ms，硬上限 50ms）/连接失败/非法 JSON/HTTP 错误/白名单外地址/熔断/并发满 → 立即返回官方 `get_relay_server` 结果；外挂退出或 `disable-hook` 后 hbbs 行为与官方完全一致。
- **官方版本自动适配**：`overlay/inject.py`（Git Patch 优先 + 锚点结构注入回退）、`overlay/verify.py`（白名单 + 逐行 diff + 官方函数逐字节一致性审计）、`compatibility.json`（commit/子模块/pristine/patched/hook 哈希）、`scripts/check-update.py`、`scripts/upgrade.sh`（备份→候选构建→全套测试→确认→切换→失败自动回滚）。
- **Web 管理（内嵌）**：运行概览、中继管理、调度策略（矩阵/权重/规则可视化编辑）、调度测试（逐节点评分明细）、运行日志、GeoIP 管理、系统设置、版本管理；深/浅色、移动端适配、中/英切换；bcrypt 管理员密码、会话过期、CSRF、登录限流、严格 CSP，无任何前端框架/CDN。
- **运维**：`./manage.sh install|migrate|status|start|stop|restart|logs|check-update|build|test|upgrade|rollback|backup|restore|enable-hook|disable-hook|set-password|uninstall`。

## 快速开始（开发/本地评测）

```bash
./scripts/fetch-upstream.sh          # 拉取官方 1.1.16 源码（固定 tag + 子模块）
./scripts/build.sh                    # 注入 overlay → 审计 → hook 测试 → 编译 hbbs → 构建 manager
./scripts/test.sh --perf              # 全套测试（约 80s；日志 build/reports/）
# 本地运行 manager（config/config.example.yaml 指向 ./data 相对路径）
./build/relay-manager -config config/config.example.yaml
```

要求：Go ≥1.23、Rust stable（Docker 镜像内固定 1.90）、Python 3、git；`scripts/common.sh` 会自动使用仓库内 `.tools/` 的本地工具链（如有）。

## 生产部署（Docker Compose）

```bash
./manage.sh install                   # 构建二进制与镜像、生成 .env/config.yaml、启动、打印一次初始管理员密码
./manage.sh migrate                   # 或：从现有官方 Docker 部署安全迁移（保留密钥/数据库/端口，旧容器保留可回退）
./manage.sh status
# 各地区中继服务器（仅官方 hbbr）：
#   scp deploy/docker-compose.hbbr.yml root@rust-sg.mq1.cn:/opt/hbbr/
#   ssh root@rust-sg.mq1.cn 'cd /opt/hbbr && docker compose -f docker-compose.hbbr.yml up -d'
```

> **正在部署？先读 [docs/deployment-guide.md](docs/deployment-guide.md)** —— 面向真实环境的分步手册：官方服务器原地迁移（客户端无感）、各地区节点部署、主+节点组网配置（节点注册/区域矩阵/规则/GeoIP）、客户端配置、防火墙端口表、部署验证清单、故障回退。

详见 [docs/deployment.md](docs/deployment.md)。管理后台仅监听 `127.0.0.1:18080`，远程运维请用 SSH 隧道或受保护内网。

## 目录结构

```
├── manager/                Go 外挂（cmd/relay-manager + internal/{config,node,geoip,health,scheduler,logging,metrics,auth,app,api,web,procstats,version}）
├── overlay/                relay_hook.rs（Rust 最小适配层）、inject.py、verify.py、compatibility.json、patches/1.1.16.patch
├── config/                 config.example.yaml（单 YAML 主配置模板）
├── deploy/                 Dockerfile.manager、Dockerfile.hbbs、docker-compose.yml、docker-compose.hbbr.yml、hbbs-entrypoint.sh
├── scripts/                check-update.py、fetch-upstream.sh、build.sh、test.sh、upgrade.sh、rollback.sh、backup.sh、restore.sh、common.sh
├── tests/                  integration/、fault/、performance/（Go 黑盒，真实二进制）、compatibility/（overlay 测试 + Rust 协议 harness）
├── docs/                   upstream-analysis.md、architecture.md、api-v1.md、deployment.md、upgrade.md、troubleshooting.md、compatibility.md、test-report.md
├── manage.sh               一键运维入口
├── Makefile / AGENTS.md / PROJECT.md / CHANGELOG.md / LICENSE / THIRD_PARTY_NOTICES.md
```

## 文档索引

| 文档 | 内容 |
|---|---|
| [docs/upstream-analysis.md](docs/upstream-analysis.md) | 官方 1.1.16 / 客户端 1.5.5 中继选择调用链、全部协商路径、为何/在哪打补丁、§06 八个问题逐条回答 |
| [docs/architecture.md](docs/architecture.md) | 组件边界、模块职责、时序、并发与容量上限、热更新、降级矩阵、安全、取舍记录 |
| [docs/compatibility.md](docs/compatibility.md) | 版本兼容矩阵、注入白名单与 16 项审计、漂移检测与升级影响范围 |
| [docs/api-v1.md](docs/api-v1.md) | 本地 HTTP API v1 全量参考（调度/认证/节点/配置/模拟/日志/GeoIP/版本）与 curl 示例 |
| [docs/deployment.md](docs/deployment.md) | 端口规划、全新安装、官方部署迁移、中继部署、环境变量、GeoIP、运维速查、安全清单 |
| [docs/deployment-guide.md](docs/deployment-guide.md) | **分步部署手册**：主服务器迁移（已跑官方服务场景）/节点服务器部署/组网配置/客户端配置/验证清单/FAQ |
| [docs/upgrade.md](docs/upgrade.md) | 自动升级流程、未知版本适配手册、失败处理、独立升级 Go 外挂、发布检查清单 |
| [docs/troubleshooting.md](docs/troubleshooting.md) | 故障排查（Hook 未生效、误判、登录、冲突、GeoIP、性能、升级、端口） |
| [docs/test-report.md](docs/test-report.md) | 实测结果、指标对照、验收对照、**未实测项如实声明**、复现方式 |

## 已验证状态（摘要）

- 上游 1.1.16：**实际编译通过**（debug + release，release 6.17 MB）；overlay 审计 16/16；Hook 单测 11/11；协议级 harness 10/10（真实 hbbs + protobuf 假客户端 + 真实 Go 管理端，覆盖双方一致、超时 31.7ms、白名单拒绝、熔断、关闭 Hook 0 请求、管理端被杀死回退官方）。
- Go：`go test -race ./...` 全通过；黑盒集成 2/2、故障 7/7；性能 100 节点 254,643 请求 0 错误、**25,463 req/s、P95 0.57 ms**、空闲 CPU **0.37%**、RSS **23–26 MB**、热更新 **0.98 s**、离线识别 1.94 s / 恢复 1.99 s（1s 周期测试配置）。
- 未实测项（无 Docker 守护进程 / 无图形客户端 / 无 MaxMind 凭据 / 无 72h）：Docker 镜像构建与容器运行链路、真实官方 GUI 客户端、真实 GeoLite2 下载、72h 持续运行。详见 [docs/test-report.md](docs/test-report.md) §6。

## 许可

本项目以 **AGPL-3.0** 发布（与上游 rustdesk-server 一致，见 `LICENSE` 与 `THIRD_PARTY_NOTICES.md`）。修改后的 hbbs 二进制/镜像分发时，请同时提供对应源码、Overlay 与构建方式（`scripts/build.sh` / `deploy/Dockerfile.hbbs`）。
