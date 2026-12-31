# AGENTS.md — 长期维护规范（所有 AI 编程工具 / 维护者必须遵守）

本项目是官方 [rustdesk-server](https://github.com/rustdesk/rustdesk-server) 的独立智能中继调度外挂。
官方兼容优先。最小化耦合，而不仅仅是最小化代码量。

## 强制规则

- 官方兼容优先。
- 最小化耦合，而不仅仅是最小化代码量。
- 官方源码只允许通过 Overlay 管理（`overlay/` + `upstream/` 临时构建目录）。
- 禁止直接维护长期偏离官方版本的完整服务端分支；`upstream/` 永不提交（`.gitignore` 已排除）。
- 禁止修改官方客户端和 hbbr（`src/hbbr.rs`、`src/relay_server.rs` 不得出现在任何 diff 中）。
- 禁止在 Rust Hook（`overlay/relay_hook.rs`）中增加独立业务功能：它只做「取双方地址 → 调外挂 → 校验版本/格式/白名单 → 超时/熔断/降级 → 限流日志」。
- Go 外挂必须能够独立升级（不重编 hbbs；保持 `/api/v1` 向后兼容：只增字段/接口，不删不改义）。
- 保持 API 向后兼容。
- 修改代码前先检查实际实现（不依据过时记忆猜测函数名/行号/字段）。
- 任何官方版本升级必须进行源码差异审查（见 `docs/upgrade.md` §3）。
- 任何重大修改必须经过真实测试（禁止编造进度与测试结果）。
- 不绕过安全校验及异常处理。
- 不引入非必要技术组件（不引入 MySQL/Redis/PostgreSQL/Node.js 运行时/前端框架/消息队列/K8s）。
- 未通过测试不得发布生产版本；生产升级必须经管理员确认。
- 保持文档、配置及代码同步。
- 保留升级及回滚能力；涉及备份/回滚/恢复的操作必须可撤销。
- 不编造开发进度和测试结果；必须区分 已实测通过 / 已实现未测试 / 模拟通过 / 环境受限未测。

## 项目特定约束

1. **补丁最小化**：官方文件只允许 `src/lib.rs`（+1 行 `pub mod relay_hook;`）与 `src/rendezvous_server.rs`（2 个调用点替换，−2/+22 行）。任何额外改动必须同步更新 `overlay/verify.py` 的 `EXPECTED_STATS` / 白名单，并在 `docs/compatibility.md` 说明理由。
2. **`get_relay_server` 保持逐字节官方原样**，始终作为降级返回值；Hook 通过 `relay_hook::select_relay(official_relay, pa, pb, relay_servers0, local_ip)` 调用，调用点必须在**每连接异步任务**上下文（禁止在 `io_loop` 主循环内 await）。
3. **修改 `overlay/relay_hook.rs` 后**：必须重新注入（`git -C upstream/rustdesk-server-<ver> checkout -- src/lib.rs src/rendezvous_server.rs && rm -f upstream/.../src/relay_hook.rs && python3 overlay/inject.py apply --upstream ...`），并更新 `overlay/compatibility.json` 的 `hook_sha256`。`inject.py apply` 幂等；若报 `partially injected`，先恢复干净源码。
4. **修改官方适配逻辑后**：`python3 overlay/verify.py audit --upstream upstream/rustdesk-server-<ver>` 必须全绿；`tests/compatibility/test_overlay.py`（真实上游克隆上的 8 项注入/审计测试）与 `tests/compatibility/run.sh`（10 个协议场景）必须通过。
5. **修改 Go 外挂后**：`gofmt`、`go vet`、`go test -race ./...`（含 `internal/api` 集成测试）、`scripts/test.sh` 黑盒套件必须通过；涉及调度逻辑需更新 `internal/scheduler` 单测；涉及 API 需同步 `docs/api-v1.md` 与 Web 页面。
6. **配置键/默认值/校验**以 `manager/internal/config` 与 `config/config.example.yaml` 为唯一事实源；新增键需 `Normalize` 默认值 + `Validate` + 示例注释 + 文档。
7. **安全底线**：调度接口默认仅回环；管理端必须会话 + CSRF + 限流；日志默认 IP 脱敏；不记录/不返回密码、令牌、license key；外挂不读取 `id_ed25519`；容器非 root、`cap_drop: ALL`、不挂载 Docker Socket。
8. **降级语义**：外挂/探测/GeoIP/日志/配置任何异常都不得让 hbbs 不可用或阻塞；所有缓存/队列/表有容量上限。
9. **测试真值**：`docs/test-report.md` 的记录必须来自 `build/reports/` 的实际输出；未测项保持如实声明。
10. **许可合规**：`LICENSE` 为 AGPL-3.0；分发修改后的 hbbs 镜像须附对应源码与构建方式（`deploy/Dockerfile.hbbs`、`scripts/build.sh`）；新增依赖须记录于 `THIRD_PARTY_NOTICES.md`。

## 常用命令

```bash
./scripts/fetch-upstream.sh --version 1.1.16     # 官方源码（固定 tag）
python3 overlay/inject.py apply --upstream upstream/rustdesk-server-1.1.16
python3 overlay/verify.py audit --upstream upstream/rustdesk-server-1.1.16
./scripts/build.sh [--debug] [--manager-only] [--hbbs-only]
./scripts/test.sh [--unit] [--perf] [--skip-compat]
./tests/compatibility/run.sh                     # 协议级 harness
./manage.sh check-update | upgrade | rollback | backup | restore | status
```

## 目录归属速查

| 路径 | 角色 | 修改前必读 |
|---|---|---|
| `overlay/relay_hook.rs` | Rust Hook（唯一进 hbbs 的自定义代码） | `docs/architecture.md` §2/§4、`docs/upstream-analysis.md` |
| `overlay/inject.py` `verify.py` `compatibility.json` `patches/` | Overlay 工具与矩阵 | `docs/compatibility.md` |
| `manager/internal/*` | Go 外挂（业务逻辑全部在此） | `docs/architecture.md` §3、`docs/api-v1.md` |
| `manager/internal/web/static/*` | 内嵌管理页面（原生 HTML/CSS/JS，无构建步骤） | 保持 CSP 严格（无内联脚本/外链） |
| `scripts/` `manage.sh` `deploy/` | 构建/升级/运维/Docker | `docs/deployment.md`、`docs/upgrade.md` |
| `tests/` | 自动化测试（Go 黑盒 + Python 工具 + Rust harness） | `docs/test-report.md` |
| `upstream/` `.tools/` `build/` `data/` `backups/` `.env` | 临时/构建/运行时产物，**不入库** | `.gitignore` |
