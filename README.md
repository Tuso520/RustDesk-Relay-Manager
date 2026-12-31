# RustDesk Relay Manager（RRM）

> **官方 RustDesk Server OSS 的独立智能中继调度外挂** —— 不改官方客户端、不改官方 hbbr、不改协议/认证/数据库；官方 hbbs 仅 2 处调用点 + 1 个新文件（+22/−2 行）即可把“轮询中继”升级为“基于双端位置、健康状态与权重的智能调度”，外挂故障时自动、即时回退官方原生调度。

[![AI-assisted](https://img.shields.io/badge/AI--assisted-yes-8a63d2)](AI-NOTICE.md) [![License](https://img.shields.io/badge/License-AGPL--3.0-blue)](LICENSE) [![Upstream](https://img.shields.io/badge/upstream-rustdesk--server%201.1.16-8a63d2)](https://github.com/rustdesk/rustdesk-server)

> **🤖 本项目为 AI 辅助开发**：架构决策与生产部署由人工把关，代码/测试/文档由 AI 多轮迭代生成；全部测试结果来自自动化实测输出，未实测项如实声明（见 [AI-NOTICE.md](AI-NOTICE.md)）。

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

> **正在部署？先读 [docs/deployment-guide.md](docs/deployment-guide.md)** —— 面向真实环境的分步手册：官方服务器原地迁移（客户端无感）、各地区节点部署、主+节点组网配置（节点注册/区域矩阵/规则/GeoIP）、客户端配置、防火墙端口表、部署验证清单、故障回退。

### 方案选择

| 场景 | 命令 | 说明 |
|---|---|---|
| **官方服务正在跑**（最常见） | `bash bootstrap.sh` → 选 1 | 自动识别官方容器，**原地迁移**：保留 ID/Key/数据库/端口，客户端无感，旧容器保留、失败自动回滚 |
| **全新安装** | `bash bootstrap.sh` → 选 2 | 从零构建并启动，自动生成 `.env` 与初始管理员密码 |
| **零构建（最快）** | `bash bootstrap.sh` → 选 3 | 直接用 GHCR 预构建镜像，不需要 Go/Rust 工具链 |
| 官方为裸进程（systemd/pm2） | 手动迁移 | 见 [deployment-guide.md](docs/deployment-guide.md) 场景 B |

**一条命令从零部署**（新机器上，root 或 sudo）：

```bash
curl -fsSL https://raw.githubusercontent.com/Tuso520/RustDesk-Relay-Manager/main/bootstrap.sh | bash
```

向导会自动：装依赖检查 → 拉取代码 → 识别你正在运行的官方 RustDesk 服务 → 引导选择方案与节点清单 → 完成部署并打印后续 3 步（管理员密码、Web 管理台、组网验证）。也可先下载审查再运行。

### 各地区中继节点（每台只需官方 hbbr）

```bash
scp deploy/docker-compose.hbbr.yml root@rust-sg.example.com:/opt/hbbr/
ssh root@rust-sg.example.com 'cd /opt/hbbr && docker compose -f docker-compose.hbbr.yml up -d'
```

节点部署完成后，在主服务器管理台「中继管理」逐台注册（或编辑 `config/config.yaml`），即可参与智能调度。完整组网（节点注册/区域矩阵/规则/GeoIP/客户端配置/验证清单）见 [docs/deployment-guide.md](docs/deployment-guide.md)。

详见 [docs/deployment.md](docs/deployment.md)。管理后台仅监听 `127.0.0.1:18080`，远程运维请用 SSH 隧道或受保护内网。

### 发布镜像（打 tag 自动发布）

推送 `v*` tag 时，GitHub Actions 自动构建并发布到 GHCR：`ghcr.io/tuso520/rrm-manager`（amd64+arm64）与 `ghcr.io/tuso520/rrm-hbbs`（官方源码在构建内完成注入→审计→hook 测试）。

## 目录结构

```
├── bootstrap.sh            一键部署向导（curl|bash 或本地运行：环境检测→官方服务识别→方案引导→部署）
├── manager/                Go 外挂（cmd/relay-manager + internal/{config,node,geoip,health,scheduler,logging,metrics,auth,app,api,web,procstats,version}）
├── overlay/                relay_hook.rs（Rust 最小适配层）、inject.py、verify.py、compatibility.json、patches/1.1.16.patch
├── config/                 config.example.yaml（单 YAML 主配置模板）
├── deploy/                 Dockerfile.manager、Dockerfile.hbbs、docker-compose.yml、docker-compose.quick.yml（GHCR 零构建）、docker-compose.hbbr.yml、hbbs-entrypoint.sh
├── scripts/                check-update.py、fetch-upstream.sh、build.sh、test.sh、upgrade.sh、rollback.sh、backup.sh、restore.sh、common.sh
├── tests/                  integration/、fault/、performance/（Go 黑盒，真实二进制）、compatibility/（overlay 测试 + Rust 协议 harness）、e2e/（端到端 25 场景）
├── docs/                   upstream-analysis.md、architecture.md、api-v1.md、deployment.md、deployment-guide.md、upgrade.md、troubleshooting.md、compatibility.md、test-report.md
├── manage.sh               一键运维入口
├── AI-NOTICE.md / Makefile / AGENTS.md / PROJECT.md / CHANGELOG.md / LICENSE / THIRD_PARTY_NOTICES.md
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
| [AI-NOTICE.md](AI-NOTICE.md) | AI 辅助开发声明：分工、质量约束、许可说明 |

## 已验证状态（摘要）

- 上游 1.1.16：**实际编译通过**（debug + release，release 6.17 MB）；overlay 审计 16/16；Hook 单测 11/11；协议级 harness 10/10（真实 hbbs + protobuf 假客户端 + 真实 Go 管理端，覆盖双方一致、超时 31.7ms、白名单拒绝、熔断、关闭 Hook 0 请求、管理端被杀死回退官方）。
- Go：`go test -race ./...` 全通过；黑盒集成 2/2、故障 7/7；性能 100 节点 254,643 请求 0 错误、**25,463 req/s、P95 0.57 ms**、空闲 CPU **0.37%**、RSS **23–26 MB**、热更新 **0.98 s**、离线识别 1.94 s / 恢复 1.99 s（1s 周期测试配置）。
- 未实测项（无 Docker 守护进程 / 无图形客户端 / 无 MaxMind 凭据 / 无 72h）：Docker 镜像构建与容器运行链路、真实官方 GUI 客户端、真实 GeoLite2 下载、72h 持续运行。详见 [docs/test-report.md](docs/test-report.md) §6。

## 许可

本项目以 **AGPL-3.0** 发布（与上游 rustdesk-server 一致，见 `LICENSE` 与 `THIRD_PARTY_NOTICES.md`）。修改后的 hbbs 二进制/镜像分发时，请同时提供对应源码、Overlay 与构建方式（`scripts/build.sh` / `deploy/Dockerfile.hbbs`）。
