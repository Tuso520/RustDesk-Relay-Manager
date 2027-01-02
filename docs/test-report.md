# 测试及验收报告

> 本报告只记录**实际执行过**的测试与测量结果。每项结果均标注证据文件（`build/reports/`，由 `scripts/test.sh --perf` 生成）并严格区分：
> **【实机通过】** 本环境真实执行通过 · **【协议级通过】** 真实 patched hbbs + 假客户端协议级验证通过 · **【模拟/单测通过】** 单元测试或 mock 验证 · **【未实测】** 受当前环境限制无法执行（见 §6）。

## 1. 测试环境

| 项 | 值 |
|---|---|
| 主机 | macOS Darwin 27.2.0 arm64（Apple Silicon 笔记本，沙箱环境，无 Docker 守护进程、`ps` 受限） |
| Go | go1.27.5 darwin/arm64（`go.mod` 目标 1.23；交叉编译 linux/amd64、windows/amd64 通过） |
| Rust | rustc 1.101.0 / cargo 1.101.0（stable）；上游 CI 基线为 1.90，`Dockerfile.hbbs` 固定 `rust:1.90-bookworm` |
| Python | 3.13.12（仅标准库） |
| 上游源码 | rustdesk-server **1.1.16**（commit `73523b31…`，子模块 `hbb_common` `83419b65…`）；客户端分析基线 1.5.5 |
| 被测二进制 | `build/relay-manager`（Go，8,079,954 bytes，linux/amd64+arm64 可交叉编译）；`build/hbbs`（release，LTO+strip，6,168,400 bytes，sha256 `fdc83265…`） |
| 执行入口 | `./scripts/test.sh --perf`（退出码 0，全部 11 个步骤 PASS） |

> 说明：本环境无 Docker，故 **Docker 镜像构建、compose 运行、`manage.sh install/migrate/upgrade` 的真实容器流程未能实机执行**（见 §6），脚本仅通过了语法检查、逻辑单测与逐行审查。

## 2. 结果总览

| 测试集 | 结果 | 证据 |
|---|---|---|
| Go 格式检查（gofmt） | **【实机通过】** 0 文件需格式化 | 终端输出 |
| `go vet ./...` | **【实机通过】** 无告警 | 终端输出 |
| `go test -race ./...`（node/config/geoip/health/scheduler/logging/auth/metrics/api） | **【实机通过】** 9 个包全部 ok，无数据竞争；api 包 36.3s（含完整 HTTP 集成） | 终端输出 |
| 黑盒集成测试（真实二进制 + HTTP） | **【实机通过】** 2/2 PASS；热更新实测 **978.6 ms** | `build/reports/integration.log` |
| 黑盒故障测试（真实二进制） | **【实机通过】** 7/7 PASS；离线识别 **1939 ms**、恢复 **1988 ms**（故障测试用 1s 检测周期/2 次阈值配置） | `build/reports/fault.log` |
| 过载压测（24 并发 × 150 请求） | **【实机通过】** 3,600 请求 0 错误，89,954 req/s，P95 **0.54 ms**，Max 1.44 ms | `build/reports/fault.log` |
| 性能套件（100 节点、8 并发、10s 持续负载） | **【实机通过】** 254,643 请求 0 错误，**25,463 req/s**，P50 0.294 ms / P95 **0.570 ms** / P99 0.750 ms，RSS 空闲 23.27 MB→负载后 26.39 MB，空闲 CPU **0.37%** | `build/reports/performance.log` |
| Python 工具测试（overlay 注入/审计/版本检查/脚本语法） | **【实机通过】** 13/13 PASS（8 项真实上游克隆注入测试 + 3 项版本检查逻辑 + 2 项脚本检查） | `unittest` 输出 |
| Rust Hook 单元测试（在注入后的 hbbs crate 内） | **【实机通过】** 11/11 PASS，连续 4 次运行稳定 | `build/reports/hook-tests.log` |
| Overlay 静态审计 | **【实机通过】** 16/16 PASS（白名单、逐行 diff、官方函数一致性、子模块固定） | `build/reports/verify-audit.json` |
| 协议级兼容 harness（真实 patched hbbs + protobuf 假客户端 + 真实 Go 管理端） | **【协议级通过】** 10/10 场景 PASS（debug 与 release 二进制均跑通） | `build/reports/compatibility.log` |
| 上游编译（debug + release） | **【实机通过】** 官方 1.1.16 + overlay 实际编译成功（release 6.17 MB） | `build/hbbs` |

## 3. 协议级兼容测试明细（`tests/compatibility/harness`）

harness 启动**真实 patched hbbs**，用官方 `hbb_common` 生成的 protobuf 消息扮演两个客户端：B 经 UDP `RegisterPeer`+`RegisterPk` 注册并等待 `PunchHole`，A 经 TCP 发送 `PunchHoleRequest`，B 回 `PunchHoleSent`，A 收 `PunchHoleResponse`。逐场景断言 **A 与 B 收到的 relay_server 完全一致**且符合预期：

| # | 场景 | 结果（release 构建实测） |
|---|---|---|
| 1 | 管理端返回可信节点（`127.0.0.1:31118`）并带 `X-RRM-Token` | PASS：两端均得 `:31118`（1.9 ms）；校验请求体含 `source_ip/target_ip/request_id` 且令牌头正确 |
| 2 | 管理端返回白名单之外的地址 `evil.example.com:21117` | PASS：拒绝并回退官方 `:31117` |
| 3 | 管理端返回 `status=fallback` | PASS：回退官方 |
| 4 | 管理端返回非法 JSON | PASS：回退官方 |
| 5 | 管理端 HTTP 500 | PASS：回退官方 |
| 6 | 管理端慢响应 600 ms、Hook 超时 30 ms | PASS：两端仍一致得到官方地址，**整段协商仅 31.7 ms**（等待被 30 ms 严格界定） |
| 7 | 管理端端口关闭（连接拒绝） | PASS：0.4 ms 内回退官方 |
| 8 | `RRM_HOOK_ENABLED=0` | PASS：完全官方选择，mock 管理端收到 **0 次请求** |
| 9 | **真实 Go relay-manager**（临时配置：2 节点 TH 区域代价 20 vs 25，GeoIP override 127/8→TH，健康探测在线） | PASS：两端均得 `:31118`（`my-01`，代价 20 < 25，0.7–2.1 ms） |
| 10 | 杀死真实 manager 后再次协商 | PASS：两端一致回退官方地址 |

其它实机验证：

- **双方一致**：所有 10 个场景 A/B 相同；测试使用 IPv6 `[::1]` 主控端 + IPv4 被控端触发官方 `PunchHole → PunchHoleSent → PunchHoleResponse` 主路径（同内网场景走 `FetchLocalAddr→LocalAddr`，harness 同样支持）。
- **P2P 不受影响**：协商消息中的 `nat_type`、`socket_addr` 等字段由官方原样传递，overlay 仅替换 `relay_server` 字符串；`ALWAYS_USE_RELAY`/`--mask` 条件未改。
- **未修改 hbbr**：静态审计确认 `src/hbbr.rs`、`src/relay_server.rs` 零改动；镜像构建不产出 hbbr。
- **官方客户端**：本环境无法运行图形化官方客户端（见 §6），但 harness 使用与官方客户端相同的 `hbb_common` 协议类型与官方握手顺序；`docs/upstream-analysis.md` 的调用链分析覆盖 TCP/WS/RelayResponse 路径。

## 4. 智能调度与功能测试覆盖

| 需求（§23.2） | 测试 | 类型 |
|---|---|---|
| 单节点 / 多节点 | Go 单测 `TestUSvsSEACompositeCost`、API/集成场景（2 节点、3 节点） | 单测+实机 |
| 同国家优先 | `TestSpecScenarios`（MY→MY 选 my-01，SG→SG 选 sg-01） | 单测 |
| 跨国家综合调度 | TH→VN 选 sg-01（25 vs 32）；ID→VN；US→TH（通配行 44 vs 45；无通配默认 50） | 单测 |
| 未知国家 | 双方未知→默认节点 `default_node`；单侧未知→`best_effort`；GeoIP 缺失默认策略实机测试 | 单测+实机 |
| IPv4 / IPv6 / v4-mapped | `TestLookupCountriesAndNormalization`（`::ffff:192.0.2.5` 归一化命中同一缓存键）；harness IPv6 主控端 | 单测+协议级 |
| 节点权重变化 | `TestWeightsAndNodeWeightChange`（权重反转结果）、priority/tie-break 测试 | 单测 |
| 禁用 / 维护 / 备用 / 离线 | `TestEligibilityAndDegraded`、`TestBackupTier`、故障测试全离线 fallback | 单测+实机 |
| 区域代价矩阵变化 | 配置热更新实机（改文件 978 ms 生效）+ 单测 | 单测+实机 |
| 同一次会话一致性 | harness 10 场景 A/B 一致；设计上单次计算经官方协议传播（无会话缓存） | 协议级 |
| 并发会话正确配对 / 同 NAT 多设备 | 过载 3,600 请求无错；无共享可变会话状态（架构保证）；`Select` 纯函数 | 实机+单测 |
| IPv4/IPv6-mapped 规范化、内网/未知、代理 VPN 场景 | 私网/回环/链路本地返回 `non_public`；`overrides` 支持内网/代理出口网段 | 单测 |

其它功能实机/单测证据：

- 节点 CRUD、默认/备用/权重/端口覆盖、手动检测、配置导出/导入、配置哈希不泄漏、密码修改轮换会话、CSRF/Origin/限流/安全头：`internal/api/api_test.go` 全部通过（`-race`）。
- GeoIP：合成 MMDB（`mmdbwriter`）加载、override 最长前缀、LRU+TTL 缓存、缺失/损坏保留旧库、httptest 更新全链路（成功/gzip/垃圾数据/404/license 占位符与不泄漏）：`internal/geoip/geoip_test.go`。
- 健康检测：状态机防抖/阈值/延迟降级/恢复、DNS 失败、SSRF 策略（链路本地拒绝、deny_cidrs、解析后钉 IP 拨号）、慢节点不阻塞、移除节点状态清理：`internal/health/health_test.go`。
- 日志：级别过滤、环形缓冲、脱敏、限流折叠、轮转/总量/保留期、坏路径不影响服务：`internal/logging/logger_test.go`。
- 配置：示例配置解析、默认值、25 类非法配置拒绝、v0 迁移、乐观并发、外部有效/损坏编辑、并发写入原子性、损坏文件修复：`internal/config/config_test.go`。

## 5. 故障测试（§23.3）对照

| 场景 | 验证 | 结果 |
|---|---|---|
| 单个中继退出 | 关闭监听 → 状态 Offline（1s 周期实测 1.94s；默认 5s 周期按阈值推导约 15–17s）→ 新会话改选健康节点 | **【实机通过】** `TestRelayOutageAndRecovery` |
| 首选中继断网/恢复 | 同端口重新监听 → 2 次成功后恢复 Online（实测 1.99s）→ 恢复首选 | **【实机通过】** 同上 |
| 所有中继离线 | select 返回 `200 fallback/no_available_node`，`/readyz` 仍 200，统计计数 | **【实机通过】** `TestAllRelaysOfflineReturnsFallback` |
| Go 外挂退出 | 杀真实 manager → harness 回退官方 | **【协议级通过】** 场景 10 |
| 外挂请求超时 | 慢 600ms 管理端 + 30ms 超时 → 31.7ms 内官方值 | **【协议级通过】** 场景 6 + hook 单测 |
| 外挂响应异常（非法 JSON/HTTP500/错误版本号） | 回退官方 + 失败计数 + 熔断打开/冷却恢复 | **【协议级通过】** 场景 4/5 + 单测 |
| 外挂返回非法中继地址 | 拒绝（白名单失败）并回退 | **【协议级通过】** 场景 2 + 单测 |
| GeoIP 数据库损坏 | 启动报告 unavailable+error，调度默认策略仍可用 | **【实机通过】** `TestGeoIPCorruptDatabaseKeepsServing`；热替换损坏保留旧库：单测 |
| 配置文件损坏 | 保留上一有效配置并记录 `last_reload_error`；API 可修复 | **【实机通过】** 集成步骤 7/8 + 单测 |
| 日志写入异常 | 日志路径父级为普通文件 → 服务与调度正常 | **【实机通过】** `TestLogSinkFailureDoesNotAffectScheduling` |
| 容器异常重启 | — | **【未实测】**（需 Docker） |
| 进程崩溃重启 | SIGKILL 后同配置重启，节点/密码持久化，恢复服务 | **【实机通过】** `TestCrashAndRestart` |
| 调度请求并发过载 | 24×150 并发全部合法应答；P95 0.54ms | **【实机通过】** `TestConcurrentSelectOverload` |
| 协商过程中节点状态变化 | 单次选择在单个不可变快照上求值；已发出的结果由官方协议携带；后续会话使用新快照 | 设计保证 + 单测（无共享可变状态） |

## 6. 受环境限制未实测的项目（如实声明）

| 项目 | 原因 | 已完成替代验证 |
|---|---|---|
| Docker 镜像构建（`Dockerfile.manager` / `Dockerfile.hbbs`）与镜像体积 ≤50MB 实测 | 本机无 Docker 守护进程 | Dockerfile 逐行审查；所有基础镜像 tag 通过 Docker Hub API 验证存在；Go 二进制静态构建与 `GOOS=linux` 交叉编译通过；hbbs 在容器同构环境（Rust 1.90 CI）由 workflow 构建 |
| `docker compose` 运行、host 网络连通、`manage.sh install/migrate/upgrade/rollback/restore` 容器链路 | 同上 | 全部脚本 `bash -n` 语法检查通过；`.env`/YAML 辅助函数与备份/恢复成员白名单逻辑由 Python/Go 测试与代码审查覆盖 |
| 真实官方图形客户端（Mac/Windows/Linux/Android/iOS）注册、在线状态、真实 P2P/局域网/强制中继/WebSocket 会话 | 无图形会话与多机网络环境 | 协议级 harness 用官方 `hbb_common` protobuf 与官方握手顺序验证协商与双方中继一致性；`WS` 入口与 TCP 共用同一 `handle_tcp` 路径（源码分析） |
| 真实官方 hbbr 数据转发（端到端远程桌面画面） | 需真实客户端 + 多机 | hbbr 未修改、使用官方镜像；调度只改变协商地址字符串，不接触数据面 |
| 真实 GeoLite2 数据库下载（需 MaxMind license）与公网 IP 国家识别准确率 | 无商业凭据；EULA 限制 | 合成 MMDB（mmdbwriter）完整覆盖加载/查询/缓存/override/更新/校验失败路径；真实库放置即生效（文档说明） |
| 72 小时持续运行 | 超出当前会话时长 | 提供 `build/reports` 性能/过载/故障短时证据；已消除竞态（`-race` 通过）与无界增长路径（环形缓冲/限流表/缓存/会话均有上限）；建议上线前按 `docs/deployment.md` 观察 |
| 生产环境迁移部署 | 无生产服务器访问权限（需求 §26.23 明确只交付本地验证与可部署物） | `migrate` 脚本含自动发现、密钥哈希校验与自动回滚逻辑 |

## 7. 性能指标对照（§22）

| 指标 | 目标 | 实测（本机 arm64 笔记本） | 结论 |
|---|---|---|---|
| 外挂空闲 CPU | 单核 ≤1% | **0.37%**（100 节点、5s 默认检测周期，5s 窗口 `getrusage` 差值） | 达标 |
| 外挂常规内存 | ≤100 MB | 空闲 **23.27 MB**，10s 满负载后 **26.39 MB**（RSS） | 达标 |
| 外挂镜像体积 | ≤50 MB（GeoIP 另计） | 二进制 8.08 MB（strip）+ alpine 基础层（未实测镜像） | 预计达标，待 Docker 环境复核 |
| 中继节点容量 | ≥100 | 100 节点配置全在线并参与评分（含 4 国区域代价矩阵与 overrides） | 达标 |
| 独立调度 API P95 | ≤10 ms | **0.570 ms**（P50 0.294 / P99 0.750 / Max 12.4 ms） | 达标（余量 >17×） |
| Hook 最大额外等待 | ≤50 ms | 默认 30 ms 超时实测整段协商 31.7 ms；硬上限 50 ms 由 `RRM_HOOK_MAX_TIMEOUT_MS` clamp(≤50) 与代码审查保证 | 达标 |
| 1000 次/秒压测 | 目标 ≥1000 rps | **25,463 req/s**（0 错误，254,643 样本/10s） | 达标（25×） |
| 离线节点识别 | ≤20 s | 1s 周期/2 阈值配置实测 **1.94 s**；默认 5s×3 阈值按状态机推导 15–17 s（逻辑由单测锁定） | 达标（默认参数为推导值） |
| 恢复节点识别 | ≤15 s | 1s/2 阈值实测 **1.99 s**；默认 5s×2 阈值推导约 10–12 s | 达标（同上） |
| 配置热更新 | ≤5 s | **0.979 s**（1s 轮询 + 原子写 + 指针切换） | 达标 |
| 持续运行 | 72 h | 未实测（见 §6） | 未验证 |
| 额外数据库服务 | 0 | 0（仅内存 + 本地文件） | 达标（设计） |
| 独立外挂业务容器 | 1 | 1（`rrm-manager`） | 达标（设计） |
| 远程数据额外转发层 | 0 | 0（外挂不接触数据面） | 达标（设计） |

测量模型说明：8 个并发 worker 持续 POST `/api/v1/relay/select`；请求体在 8 个 IP 间轮换（覆盖 override 命中、`/25` 与 `/24` 最长前缀、非公网、公网未命中 5 种查询路径）；服务端 100 节点全部 online；客户端与 manager 同机（回环），因此**不含真实网络 RTT**。独立外挂 API 性能不等于 hbbs 整体连接处理能力。

## 8. 验收标准对照（§23.5）

| 验收项 | 结论 | 依据 |
|---|---|---|
| 官方原有功能无明显退化 | 通过（协议级） | harness 10 场景；`get_relay_server` 逐字节未改；P2P 字段未动；hbbr 未改；关闭 Hook 时 0 请求访问外挂 |
| 中继双方选择一致 | 通过 | harness 每场景断言 A==B |
| 节点离线后新会话可选其他节点 | 通过 | 故障测试（真实二进制） |
| 外挂停止后官方服务正常 | 通过 | harness 场景 7/10（真实 manager 被杀） |
| 不修改官方客户端及 hbbr | 通过 | 静态审计 + 仓库分析记录 |
| 调整外挂功能无需重编 hbbs（API 兼容前提下） | 通过（设计+测试） | Go 外挂独立二进制/镜像；harness 用真实 manager 联调证明接口解耦 |
| 官方升级可统一流程重新适配 | 实现完成，部分实测 | `scripts/upgrade.sh` + overlay 工具 13 项测试；实际新版本上游不存在（1.1.16 为最新）故真实跨版本适配未发生 |
| 升级失败不影响现有生产版本 | 实现完成，逻辑审查 | 候选构建/测试失败不触碰生产；切换后健康检查失败自动回滚（脚本逻辑 + 代码审查，容器层未实测） |
| 所有核心功能具有实际测试证据 | 是 | 见 §2–§5 与 `build/reports/` |

## 9. 复现方式

```bash
./scripts/fetch-upstream.sh            # 官方 1.1.16 源码（固定 tag + 子模块）
./scripts/build.sh                      # 注入 + 审计 + hook 测试 + 编译 hbbs + manager
./scripts/test.sh --perf                # 全部 11 步（约 80s），日志写入 build/reports/
./scripts/test.sh --unit                # 仅 Go 单测 + Python 工具测试（约 45s）
./tests/compatibility/run.sh            # 单独运行协议级兼容 harness（10 场景）
```

## 10. 代码审查与回归验证（2027-01-01）

对全部模块做了一轮系统性代码审查（Go 10 包 / Rust hook / Python 工具 / Web 前端 / shell 与 Docker 资产），并重新执行全量测试。

### 10.1 审查发现并已修复的缺陷

| # | 位置 | 问题 | 严重度 | 修复 |
|---|---|---|---|---|
| 1 | `manager/internal/geoip/geoip.go` `Lookup` | mmap 后的 MMDB reader 在 `Reload` 热替换时被关闭，而 `Lookup` 在释放 `s.mu` 后仍继续使用该 reader —— 数据库更新瞬间与调度请求并发时存在 use-after-close（可能 SIGSEGV） | 中（低概率/高影响） | `Lookup` 全程持有 `RLock`（查询耗时微秒级，无实际争用）；新增回归测试 `TestLookupDuringHotSwap` |
| 2 | `manager/internal/app/app.go` `hookToken` | 配置热更新回调写入 `hookToken`（`HookTokenFile` 路径）与 HTTP 处理器并发读取之间无同步保护 —— Go 内存模型下的数据竞态 | 低-中 | 字段改为 `atomic.Value`；保留"环境变量优先 + 文件 token 热更新"语义 |

### 10.2 审查确认无问题的关键面

- 配置：`KnownFields` 严格解析、默认值/校验完备、原子写（temp+fsync+rename+dir fsync）、乐观并发、损坏文件可被 API 修复。
- 调度：快照输入一致性、确定性 tie-break（default → priority → weight → id）、规则/备用/默认节点语义与文档一致。
- 健康：DNS 解析钉扎（防 rebinding）、地址策略（防 SSRF）、阈值防抖状态机正确。
- 安全：bcrypt(11)、CSRF/Origin 校验 + 常量时间比较、登录限流与会话表有界、全部请求体 `MaxBytesReader` + 未知字段拒绝、严格 CSP、调度 API 仅回环/显式网段、前端所有动态插值经 `esc()`（无 XSS 面）、静态文件服务无路径穿越。
- Rust hook：单次外置超时（30ms/硬上限 50ms）、有界并发（try_acquire 即降级）、熔断指数退避、响应 2KB 上限、白名单校验拒绝 scheme/路径/控制字符/端口歧义、全路径 fail-open。
- 运维：`uninstall --purge` 三重确认（显式环境变量 / 交互输入 DELETE / 自动 pre-purge 备份）；`restore.sh` 删除路径为固定白名单；端口配置单源（`RRM_API_PORT`）；Docker 非 root + `cap_drop: ALL` + `no-new-privileges` + manager 只读根文件系统。

### 10.3 记录在案的低危观察项（评估后不改代码）

1. `PUT /api/v1/config` 走 `encoding/json`：手工构造 JSON 省略 `server.enabled` 时语义为 false，与 YAML 解析的默认 true 不对称。GET→PUT 回传不受影响（GET 始终包含该字段，json tag 无 omitempty）。
2. `auth.GeneratePassword` 存在模运算偏置（256 % 58）：20 字符下实际熵仍 >115 bit，无实际风险。
3. `health.Prober` 多候选 DNS 拨号在 `perTry < 100ms` 时退化为全超时，最坏 4×timeout；`cycleRunning` CAS 已防止周期堆叠。
4. `app.Status()` 中 GeoIP 不可用分支为恒 `"ok"` 的冗余代码（语义正确：GeoIP 缺失属预期降级，不影响健康状态判定）。

### 10.4 修复后回归验证（实际输出，见 `build/reports/`）

- `go test -race -count=1 ./...`（manager）：10 个测试包全部 `ok`。
- `TestLookupDuringHotSwap` 连续 5 次 `-race` 运行无 DATA RACE、功能正确。
- 黑盒集成 + 故障套件：`ok`（integration 4.6s / fault 12.1s）。
- 协议级兼容 harness：10 passed, 0 failed（使用修复后重建的 `build/relay-manager` 与 release `build/hbbs`）。
- Overlay 静态审计：16/16 PASS；Rust hook 单测 11/11。
- `gofmt`/`go vet`/`py_compile`/`bash -n` 全部干净。

## 11. 端到端深度实测（2027-01-01，`tests/e2e/`）

从零搭建完整本地环境并实测全部功能链路：patched release hbbs 1.1.16 + relay-manager 1.0.0 + 3 个模拟中继节点（TCP 监听器）+ 合成 GeoLite2 MMDB（`tests/tools/genmmdb` 生成）+ 协议级假客户端（loopback 双栈：A=::1、B=127.0.0.1/内网 IP，经 GeoIP overrides 映射为 CN/US/TH）。**25/25 场景 PASS**，证据与原始日志在 `build/e2e/`，可视化报告 `build/reports/e2e-report.html`。

| 组 | 场景 | 结果 |
|---|---|---|
| 功能（API） | force 规则命中、矩阵调度（逐节点评分对比）、MMDB 真实查询路径、/status 全字段、/version、GeoIP 状态 | 6/6 |
| 协议级（真实 hbbs+假客户端+真实 manager） | CN→US force→sg-01、CN→TH 矩阵→th-01（双端 relay 一致，1~2ms 内完成） | 2/2 |
| 故障注入 | SIGKILL manager→协商回退官方轮转；连续 3 次失败→熔断打开（hbbs 日志 `circuit opened`，第 4 次协商 0 请求直通回退）；重启 manager→调度恢复 | 3/3 |
| 热更新 | 禁用节点立即改变调度（API+协议双验证）；恢复节点 force 重新生效；MMDB 文件热替换（SG→US 自动加载）；GeoIP override 热更新在真实协议流生效 | 5/5 |
| 压力/竞争 | 8 并发 × 6s = 1762 次调度 + 每秒配置热更新竞争：0 错误、0 冲突丢失、无 panic | 1/1 |
| 模糊测试 | 坏 JSON/超大字符串/错误类型/重复键/Unicode 注入/空对象/数组根 → 全部安全拒绝（无 5xx） | 1/1 |
| Web UI（真实浏览器） | 登录页（headless Chrome 真图）、运行概览、运行日志自动刷新、调度测试页逐节点评分（sg-01=7.00[规则]/my-01=24.50/th-01=32.20） | 4/4 |

过程中发现并修复的问题：
1. harness 假客户端固定 bind 127.0.0.1，无法做多地理对 → 扩展 `--geo/--relay-list/--geo-repeat` 与可变 peer id（规避官方 RegisterPk TOO_FREQUENT 频率限制）。
2. `run_e2e.py` 首版端口检测用 bind 误报 TIME_WAIT → 改为 connect 探测；`metrics.Avg` 环形窗口统计失真 → 改为窗口内计算（含单测回归）。
3. e2e 初版两处测试自身缺陷（F3 区域矩阵对称平手、F1 target 未指向 override 网段）——修正后由产品代码正确行为确认。

## 12. GitHub Actions CI 实测（2027-01-01，Linux ubuntu runner）

`test` workflow 三个 job 在 commit `5392194` 全部 **success**（run 53062888411）：
Go unit + API tests、Python overlay tooling tests、Overlay build + hook tests + protocol harness（含 10 个协议场景，artifact `compatibility-reports` 45KB 含逐场景 hbbs 日志）。`build` / `release` workflow 此前已 success（`50b5ed2`，GHCR 镜像已发布）。

CI 与本地 macOS 的环境差异及修复（均经真实 CI 失败日志定位）：
1. **db 模板缺失**：全新 checkout 无 `db_v2.sqlite3` → `scripts/build.sh` 与 `tests/compatibility/run.sh` 增加有界 one-shot hbbs 自愈生成（`timeout 8`）。
2. **依赖解析漂移**：harness `Cargo.lock` 原被 gitignore，CI 每次重解析 → 提交 lock 固定；并 pin `url =2.4.0`（去掉 idna 1.x→ICU4X 重数据表）、`serde_json =1.0.140`（去掉 zmij）。
3. **IPv6 环回**：runner 无 IPv6 时官方 `listen_any` 回落 IPv4-only，harness 硬编码 `[::1]` 被拒 → Peer A 先试 `::1` 再回落 `127.0.0.1`。
4. **E0277（rustls-platform-verifier 0.3.4）**：该 crate 是 hbb_common 的 **Linux 专属依赖**（macOS 不编译，故本地无法复现）；它声明 `rustls-webpki 0.102 default-features=false`，`impl std::error::Error for webpki::Error` 受 `std` feature 门控。hbbs 经 sqlx/reqwest→rustls/std 获得 std；harness 无此链路且 rustls 0.23.49 用 webpki 0.103，致 webpki 0.102 缺 std → `others.rs:234` E0277。修复：harness 增加 Linux 门控直接依赖 `rustls-webpki =0.102.8 features=["std"]`；`cargo tree -e features --target x86_64-unknown-linux-gnu` 确认 std 启用，CI 编译通过。
5. **诊断增强**：harness panic hook 镜像到 stdout；`run.sh`  tee 编译/运行日志并在失败时打印 tail 与逐场景 hbbs.log，保证 CI 失败可追溯。

环境受限声明：macOS 无 Linux 交叉 C 工具链（ring/zstd-sys build script 无法跨编译），Linux 侧编译与场景由上述 CI run 实测验证；本地 macOS 回归 10/10 通过。

## 13. v1.0.1 回归（2027-01-02，macOS arm64）

- 变更范围：GeoIP `update_url` 的 `${YYYY-MM}` 占位符与月初 404 月回退（commit `2da2262`，含 `TestUpdateMonthlyPlaceholderFallsBackOn404`）；版本号 1.0.1；示例配置/`manage.sh` 默认 sg-01 地址更正为 `rust.mq1.cn:21117`。
- 实测（2027-01-02）：`gofmt -l` 无输出；`go vet ./...` 通过；`go test -race -count=1 ./...` 10 个测试包全部 `ok`（api 36.2s、auth 4.5s、config 1.7s、geoip 3.3s、health 1.9s、logging 1.3s、metrics 1.2s、node 1.2s、scheduler 1.2s）。
- 本次未改 Hook/Overlay/协议路径，未重跑协议 harness、e2e、perf；最近一次全量结果见 §10–§12。

## 14. v1.0.1 生产发布与域名切换（2027-01-02，生产 116.251.216.172）

- DNS：`rust-my.mq1.cn A 166.1.249.193` 经 Mac、主服务器、my-01 三端解析一致。
- 发布：main `0101ea6` 推送，tag `v1.0.1` 推送；GHCR `ghcr.io/tuso520/rrm-manager:1.0.1` 已构建可拉取（生产 `docker pull` digest `sha256:476c30cc172aa13e…`）。
- 生产变更：先 `./manage.sh backup`（`backups/rrm-backup-20270102-111752.tar.gz`）；`/opt/rrm` 切至 `v1.0.1`；`.env` 改为 `RRM_MANAGER_IMAGE=rrm-manager:1.0.1`、`RELAY_SERVERS=rust.mq1.cn:21117,rust-my.mq1.cn:21117`；`config.yaml` 中 my-01 地址改为 `rust-my.mq1.cn:21117`、`geoip.update_url` 改为 `${YYYY-MM}` 模板；`docker compose up -d` 重建两个容器（秒级中断）。
- 实测验证：`rrm-manager`（1.0.1）与 `rrm-hbbs` 均 healthy；`/readyz` nodes=2；manager 启动日志 `version=1.0.1 commit=0101ea6…`；五组调度返回：CN→US / US→CN / CN→CN = `my-01`（`rust-my.mq1.cn:21117`），US→SG / US→MY = `sg-01`（`rust.mq1.cn:21117`）；hbbs `relay-servers` 白名单为域名列表；my-01 经域名健康探测 online（44.8ms）。
- GeoIP：启动即自动更新成功（DBIP-Country-Lite，sha256 `a2d8a07ed22d`）。2027-01 月库当前已发布（HTTP 200），**生产实际走的是当月库**；月初 404 回退分支仅由单元测试 `TestUpdateMonthlyPlaceholderFallsBackOn404` 覆盖，生产未触发。
- 未验证：真实 RustDesk 客户端经域名中继的跨境会话。回滚路径：`.env` 恢复 `rrm-manager:1.0.0` 与旧 `RELAY_SERVERS`、`config.yaml.bak-v1.0.1-*` 还原后 `docker compose up -d`。
