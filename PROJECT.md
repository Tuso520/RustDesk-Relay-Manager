# PROJECT.md — 项目需求基线（与 `RDRM.md` 同步）

原始需求全文见仓库根目录 `RDRM.md`（V1.0）。本文件是开发所依据的基线摘要与交付对照，任何需求变更以 `RDRM.md` 为准并同步更新本文件。

## 1. 项目定位

- 名称：RustDesk Relay Manager（RRM）；性质：RustDesk Server OSS 的**独立智能中继调度外挂**。
- 部署：Linux / Docker / Docker Compose；适用全球多地区自建网络。
- 不是 RustDesk 二次开发分支：官方源码是随时可替换的上游依赖，仅经 Overlay 注入最小 Hook。

## 2. 核心设计原则（§02）

最小化耦合，而不仅仅是最小化代码量。设计优先级：**官方兼容性 > 运行稳定性 > 最小耦合 > 易维护性 > 轻量化 > 功能丰富程度**。
13 条原则原文见 `RDRM.md` §02；核心落地：官方源码仅 Overlay 管理；不改客户端/hbbr/协议/认证/数据库；外挂不接触数据面；外挂异常不得影响官方服务；可独立安装/升级/停用/卸载；全部功能实际编译测试。

## 3. 建设目标（§03）

多中继管理 · 地理位置识别 · 智能中继调度 · 节点健康检测 · 自动故障切换 · 动态配置 · 可视化管理 · 故障降级 · 官方升级适配 · 一键运维。

## 4. 技术架构与选型（§04）

- 智能调度外挂 **Go**（单二进制、Web Embed）；官方源码适配 **Rust**（relay_hook.rs）；自动补丁工具 **Python 3**（stdlib）；部署运维 **Shell**；管理页面 **原生 HTML/CSS/JS**；配置 **YAML**；GeoIP **MMDB**；通信 **本地 HTTP API v1**；状态 **内存** + 本地文件；日志 结构化+轮转；容器 **Docker Compose**；CI **GitHub Actions**；版本 **Git**。
- 禁止：MySQL/Redis/PostgreSQL/Node.js 运行时/Vue/React/消息队列/K8s/微服务。
- 四个部分：官方服务（hbbs/hbbr/客户端）· Rust Relay Hook（最小适配）· Go Relay Manager（核心外挂）· Upstream Adapter（自动适配）。

## 5. 第一版范围（§05）

必须实现：最小接口适配、节点管理、健康检测（TCP/DNS/在线）、故障切换、GeoIP 双端国家识别、智能调度（区域代价+权重+健康）、配置管理（YAML/校验/热更新）、调度测试、运行监控、轻量 Web 管理、故障降级、自动适配、自动构建、运维管理。
后续扩展（保留接口不实现）：连接数/带宽负载调度、协议级健康检测、多国探针、延迟丢包采集、ASN/ISP、告警、历史统计。
明确不做：客户端/hbbr/协议/视频优化/P2P/设备管理/权限体系/文件传输/计费/ID 集群/K8s/Pro 依赖。

## 6. 关键规格基线

| 主题 | 基线 |
|---|---|
| 补丁（§07） | Overlay 模式；新增独立 `relay_hook.rs` + 最少调用入口；异步非阻塞、连接复用、有界并发、超时/熔断/降级；保持官方 `get_relay_server` 完整；缓存不得破坏会话一致性 |
| 节点（§08） | 字段：id/name/address/port/country/region/city/enabled/weight/priority/default/maintenance/description + status/latency/last_check/last_online；CRUD/默认/备用/权重/手动检测/维护/导入导出/热更新；删除禁用维护只停新会话 |
| 健康（§09） | 默认 5s / 2s / 3 次离线 / 2 次恢复；异常阈值可配；并发有上限；状态 Online/Degraded/Offline/Disabled/Maintenance/Unknown；防抖；TCP 可达不等于中继协议正常（界面日志须区分） |
| GeoIP（§10） | 本地 MMDB；IPv4/IPv6/v4-mapped；缓存有上限；自定义网段；自动/手动更新；先校验后替换；失败保留旧库；缺失走默认策略；只信任连接层验证地址；遵守授权条款、凭据不入库；结果仅为公网出口位置 |
| 调度（§11） | 双端综合；默认 `区域×70% + 健康×20% + 配置×10%`；归一 0–100 越低越优；权重可调；离线直接排除；稳定 tie-break；缺失可解释降级；矩阵为估算值非真实延迟；规则匹配；会话一致性（双方同一中继、顺序无关、同 NAT 不串扰、并发不配对错、协商中状态变化不影响本次、不以 IP 对作为唯一会话标识） |
| 降级（§12） | Fail-open 并保持官方安全校验；各异常场景明确处理；官方原生中继配置独立存在；降级时明确备用清单与节点状态差异、记录原因、尽量避免已知离线节点；故障切换仅针对新会话 |
| API（§13） | `127.0.0.1:18080`；`POST /api/v1/relay/select` + `healthz/readyz/status/nodes(+CRUD+check)/config/scheduler/test/logs/version`；管理接口与调度接口独立访问控制；超时 30ms、最大 50ms、不重试、连接复用、有界并发、熔断、严格校验、限制体大小、v1 兼容 |
| Web（§14） | Embed 内嵌；无前端容器/大框架；简洁紧凑专业、桌面+手机、中文默认预留 i18n、统一状态色；8 个页面（概览/中继/策略/测试/日志/GeoIP/设置/版本）；安全（本地/受保护网络、管理员认证、安全哈希、无固定默认密码、会话过期/登出、CSRF、不泄露凭据、不做复杂权限）；不暴露 Docker Socket 做 Web 升级 |
| 配置（§15） | 单一 YAML；示例结构见 `config/config.example.yaml`；人工+Web 修改；完整校验；合法热更新；原子写；错误不替换；保留上一有效；防并发覆盖；版本升级迁移；敏感凭据用环境变量/受保护文件 |
| 自动适配（§16） | 固定官方 Tag/Commit/子模块；记录版本与镜像 Digest；兼容矩阵；保留上一可用；Python 工具（下载/校验/检查/注入/去重/diff/白名单/超范围检查/编译/兼容测试/报告/失败原因）；禁止行号定位、大范围正则、整文件覆盖、跳过测试、把编译当运行兼容；升级流程（检查→构建候选→测试→镜像→报告→管理员确认→备份→部署→检查→异常自动回滚）；影响范围表 |
| 目录（§17） | 见 README 目录结构；`overlay` 为唯一依赖官方内部结构的适配层；`upstream` 为临时目录不提交 |
| 部署（§18） | 主服务器 hbbs+hook+manager（+本地 hbbr 可选）；其他地区仅官方 hbbr；保留 ID 域名/密钥/数据库；不改端口；外挂不持私钥；不影响 FRP/Xray/VPN；外挂自动重启；hbbs 不强依赖外挂；日志有上限；镜像固定版本不用 latest；amd64 并尽量 arm64；客户端中继留空 |
| 运维（§19） | `manage.sh` 子命令全集；全新安装、官方部署迁移、指定版本、非交互构建测试、升级前检查、备份恢复、恢复官方原版、失败回滚、清晰错误、幂等、禁止误删密钥/数据/其他容器、卸载默认保留数据、高风险操作有保护 |
| 日志（§20） | 启动停止/版本/配置/GeoIP/节点上下线/维护禁用/选择结果与原因/耗时/超时降级/升级回滚/管理修改；DEBUG/INFO/WARN/ERROR 默认 INFO；结构化；默认 IP 脱敏；不记录画面/文件/密码；默认 7 天；单文件与总量上限；高频错误限流；日志失败不影响调度 |
| 安全（§21） | 17 条：不绕过官方认证、不持私钥、调度接口不公网、管理页面认证、返回地址属授权清单、参数校验、防 SSRF 与 DNS rebinding、有界资源、防并发耗尽、不记敏感信息、容器最小权限、不挂 Docker Socket、升级校验来源完整性、依赖固定、许可合规、发布修改版 hbbs 附源码构建声明 |
| 性能（§22） | 空闲 CPU≤1%、内存≤100MB、镜像≤50MB（GeoIP 另计）、≥100 节点、API P95≤10ms、Hook 额外等待≤50ms、1000 rps、离线≤20s、恢复≤15s、热更新≤5s、72h、0 额外 DB、1 外挂容器、0 数据转发层；报告须注明环境与测量 |
| 测试（§23） | 官方兼容/智能调度/故障/升级四类自动化测试；验收标准；区分已实测/已实现未测/模拟/受限；禁止编造 |

## 7. 最终交付物对照（§25）

| # | 交付物 | 位置 | 状态 |
|---|---|---|---|
| 01 | 完整 Go 外挂源码 | `manager/`（`cmd/relay-manager` + `internal/*` + 内嵌 `web/`） | 完成，`go test -race ./...` 通过 |
| 02 | 最小 Rust Hook 源码 | `overlay/relay_hook.rs` | 完成，11 项单测通过 |
| 03 | Python 自动适配工具 | `overlay/inject.py`、`overlay/verify.py`、`scripts/check-update.py` | 完成，13 项工具测试通过 |
| 04 | 官方源码 Overlay 补丁 | `overlay/patches/1.1.16.patch`、`overlay/compatibility.json` | 完成，16 项审计通过 |
| 05 | Web 管理页面 | `manager/internal/web/static/{index.html,app.js,style.css,favicon.svg}`（embed） | 完成，8 页面 |
| 06 | 标准 YAML 配置模板 | `config/config.example.yaml` | 完成，单测解析通过 |
| 07 | Dockerfile | `deploy/Dockerfile.manager`、`deploy/Dockerfile.hbbs` | 完成（无 Docker 环境未实机构建，见测试报告 §6） |
| 08 | Docker Compose 部署文件 | `deploy/docker-compose.yml`、`deploy/docker-compose.hbbr.yml` | 完成 |
| 09 | 一键运维脚本 | `manage.sh` + `scripts/*.sh` | 完成（语法检查 + 逻辑测试；容器链路未实机） |
| 10 | 自动化测试代码 | `manager/internal/*_test.go`、`tests/{integration,fault,performance,compatibility}/` | 完成，全部通过（见 `docs/test-report.md`） |
| 11 | GitHub Actions 工作流 | `.github/workflows/{build,test,upstream-check}.yml` | 完成 |
| 12 | 官方源码分析文档 | `docs/upstream-analysis.md` | 完成 |
| 13 | 系统架构文档 | `docs/architecture.md` | 完成 |
| 14 | API 接口文档 | `docs/api-v1.md` | 完成 |
| 15 | 安装部署手册 | `docs/deployment.md` | 完成 |
| 16 | 官方升级适配手册 | `docs/upgrade.md`、`docs/compatibility.md` | 完成 |
| 17 | 故障排查手册 | `docs/troubleshooting.md` | 完成 |
| 18 | 版本兼容矩阵 | `overlay/compatibility.json` + `docs/compatibility.md` | 完成（1.1.16 verified） |
| 19 | 测试及验收报告 | `docs/test-report.md` | 完成（含未实测声明） |
| 20 | 开源许可证及第三方声明 | `LICENSE`（AGPL-3.0）、`THIRD_PARTY_NOTICES.md` | 完成 |
| 21 | AGENTS.md 开发维护规范 | `AGENTS.md` | 完成 |
| 22 | PROJECT.md 项目需求基线 | 本文件 | 完成 |

## 8. 开发执行顺序与现状（§24）

| 阶段 | 内容 | 状态 |
|---|---|---|
| 一、技术可行性验证 | 官方源码分析 → 最小 Hook → 最小 Go 调度接口 → 真实 hbbs 协议级闭环（双方同一中继、P2P 不受影响、外挂退出/超时/降级） | **完成并实测**（harness 10/10，真实 hbbs + 真实 manager） |
| 二、核心外挂开发 | 节点/健康/GeoIP/调度/矩阵/热更新/日志/API/单测集成测试 | **完成并实测** |
| 三、管理及升级体系 | Web 管理与安全、自动补丁、版本检查、自动构建、Actions、Compose、运维脚本 | **完成**（Web/补丁/测试实测；Docker 容器链路受环境限制未实机） |
| 四、综合验证及交付 | 功能/故障/并发性能/安全/版本适配/容器部署/文档/测试报告/可部署输出；生产迁移需授权 | **本地验证与交付物完成**；容器部署与生产迁移按 §26.23 未宣称完成 |

## 9. 未完成 / 后续事项

- 在具备 Docker 的环境执行 `./manage.sh install → status → backup → restore → upgrade（无新版本时用 --version 同版本演练）→ rollback → uninstall` 实机验证并更新 `docs/test-report.md` §6。
- 72h 持续运行观察与真实多地区 hbbr 延迟实测后校准 `regional_cost` 矩阵。
- 首个官方新版本（>1.1.16）发布后按 `docs/upgrade.md` §3 完成首次真实跨版本适配并更新矩阵。
