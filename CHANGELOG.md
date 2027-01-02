# Changelog

本项目遵循语义化版本；格式参考 Keep a Changelog。

## [1.0.1] - 2027-01-02

### 新增

- **GeoIP 月库占位符与月初 404 回退**：`geoip.update_url` 支持 `${YYYY-MM}`（替换为当前 UTC 月份）；当月初新库尚未发布（HTTP 404）时自动回退最多前 3 个月；全部候选均 404 时保留旧库并记录错误。`manager/internal/geoip/geoip_test.go` 覆盖回退顺序与全部失败分支。
- **HBbr 节点编排密钥修复**：`deploy/docker-compose.hbbr.yml` 启动命令改为 `hbbr -k _`，从挂载的 `hbbr-data` 读取与主服务器一致的密钥（原命令未显式传 `-k`）。
- **默认节点地址更正**：`config/config.example.yaml` 与 `manage.sh` 默认 `RELAY_SERVERS` 的 sg-01 地址改为实际可解析的 `rust.mq1.cn:21117`（原 `rust-sg.mq1.cn` 无 DNS 记录）；my-01 使用 `rust-my.mq1.cn:21117`。

## [1.0.0] - 2027-01-01

首个完整版本：官方 rustdesk-server 1.1.16 的独立智能中继调度外挂（Go 外挂 + Rust 最小 Hook + Overlay 自动适配工具 + 内嵌 Web 管理 + 运维脚本）。

### 新增

- **Go Relay Manager**（`manager/`，单二进制 + embed Web）
  - 节点管理：CRUD、默认/备用、权重/优先级、启用/禁用/维护、手动检测、YAML/Web 导入导出、热更新（约 1s）。
  - 健康检测：DNS+TCP 探测（钉 IP 防 rebinding、SSRF 地址策略）、并发上限、阈值防抖（Unknown/Online/Degraded/Offline）、延迟降级、恢复阈值。
  - GeoIP：MMDB 读取、IPv4-mapped 规范化、LRU+TTL 缓存、CIDR overrides、校验后原子替换的自动/手动更新、失败保留旧库与 `.bak`。
  - 智能调度：`地理 70% + 健康 20% + 配置 10%`、区域代价矩阵（通配行/同国/同洲/默认降级）、`0.6·max+0.4·avg` 双端合成、force/prefer 规则、默认节点策略、备用层级、确定性 tie-break、`backup_node`/`default_node`/`regional_priority`/`best_effort` 原因码。
  - 配置：严格 YAML（未知字段拒绝）、默认值/校验、v0→v1 迁移、原子写、revision 乐观并发、损坏文件可修复、SIGHUP 重载。
  - 日志/统计：JSON 结构化、轮转与总量/保留期、IP 脱敏、高频限流折叠、环形缓冲查询；调度/降级/节点/延迟统计。
  - 安全：bcrypt 管理员密码（无默认密码）、会话+CSRF+Origin 校验、登录限流、Hook 来源限制与常量时间令牌、严格 CSP 安全头、请求体限制、未知字段拒绝。
  - HTTP API v1：`/relay/select`、`/healthz`、`/readyz`、`/status`、`/nodes*`、`/config*`、`/scheduler/test`、`/logs`、`/version`、`/geoip*`、`/auth/*`。
  - Web 管理页面（8 页）：运行概览、中继管理、调度策略、调度测试（逐节点评分）、运行日志、GeoIP 管理、系统设置、版本管理；深浅色、移动端、中英切换。
- **Rust Hook**（`overlay/relay_hook.rs`）
  - 异步 `reqwest` 连接池、`no_proxy`、外置单次超时（默认 30ms，硬上限 50ms）、信号量有界并发（`try_acquire` 即失败降级）、熔断（阈值+指数退避冷却）、响应体 2KB 上限、`api_version`/JSON/白名单校验、限流告警与计数。
- **Overlay 工具链**
  - `overlay/inject.py`：commit/子模块/pristine 哈希校验 → `git apply` 优先 → 锚点结构注入回退 → 失败回滚 → 幂等；未知版本必须显式 `--allow-unknown`（candidate）。
  - `overlay/verify.py`：16 项静态审计（白名单、逐行 diff、官方 `get_relay_server` 逐字节一致、子模块固定、无 hbbr 改动）。
  - `overlay/compatibility.json` + `overlay/patches/1.1.16.patch`（官方 1.1.16 已验证）。
- **构建/升级/运维**
  - `scripts/check-update.py`、`fetch-upstream.sh`、`build.sh`、`test.sh`、`upgrade.sh`（备份→候选→全测→确认→切换→健康检查→自动回滚）、`rollback.sh`、`backup.sh`、`restore.sh`、`common.sh`。
  - `manage.sh`：install/migrate/status/start/stop/restart/logs/check-update/build/test/upgrade/rollback/backup/restore/enable-hook/disable-hook/set-password/admin-password/uninstall。
  - `deploy/`：`Dockerfile.manager`、`Dockerfile.hbbs`、`docker-compose.yml`（host 网络、非 root、只读根文件系统、cap_drop）、`docker-compose.hbbr.yml`、`hbbs-entrypoint.sh`。
  - `.github/workflows/`：`test.yml`、`build.yml`、`upstream-check.yml`。
- **测试**
  - Go 单测+API 集成（`-race`）、黑盒集成/故障/性能（真实二进制）、Python overlay 工具测试、Rust hook 单测（11）、协议级兼容 harness（真实 patched hbbs + protobuf 假客户端 + 真实 Go 管理端，10 场景）。
- **文档**：`docs/` 全套 9 篇（含 `deployment-guide.md` 分步部署手册）、`README.md`、`AGENTS.md`、`PROJECT.md`、`AI-NOTICE.md`、`THIRD_PARTY_NOTICES.md`、`LICENSE`（AGPL-3.0）。
- **傻瓜式部署**：`bootstrap.sh` 一键向导（curl|bash 或本地运行：环境检测 → 官方服务识别 → 方案引导 → 部署 → 后续指引）；`deploy/docker-compose.quick.yml` 零构建 GHCR 镜像部署；`.github/workflows/release.yml` 打 tag 自动发布 `ghcr.io/tuso520/rrm-manager`（amd64+arm64）与 `ghcr.io/tuso520/rrm-hbbs`；`AI-NOTICE.md` AI 辅助开发声明。

### 验证摘要（2027-01-01，macOS arm64 笔记本，无 Docker）

- `./scripts/test.sh --perf` 全部 11 步 PASS。
- 性能：100 节点、10s、254,643 请求 0 错误，25,463 req/s，P95 0.57ms，空闲 CPU 0.37%，RSS 23–26MB；热更新 0.98s；离线识别 1.94s / 恢复 1.99s（1s 周期配置）。
- 协议 harness：10/10（双方一致、超时 31.7ms 回退、白名单拒绝、熔断、关闭 Hook 0 请求、真实 manager 联调与被杀回退）。
- 未实测项：Docker 镜像构建/容器运行链路、真实 GUI 客户端、真实 GeoLite2 下载、72h 运行（见 `docs/test-report.md` §6）。
