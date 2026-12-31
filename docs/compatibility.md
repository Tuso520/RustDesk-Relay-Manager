# 版本兼容矩阵与升级适配

## 1. 组件版本

| 组件 | 版本 | 说明 |
|---|---|---|
| Go Relay Manager | 1.0.0 | 独立镜像/二进制，可独立升级 |
| Rust Hook（`overlay/relay_hook.rs`） | 1.0.0 | 随 hbbs 镜像编译 |
| Overlay 工具/格式 | 1.0.0 | `overlay/compatibility.json` schema 1 |
| 本地 HTTP API | v1 | 向后兼容；新增字段只做追加，不删除/不改义 |
| 官方 RustDesk Server OSS | **1.1.16（verified）** | tag `1.1.16`，commit `73523b31cfd25d77dee862e6fc9f5e1fb5e485ef`，子模块 `libs/hbb_common` `83419b6549636ee39dacef7776c473f5802e08d6` |
| 官方 hbbr | `rustdesk/rustdesk-server:1.1.16` | 原版镜像，零修改 |
| 官方客户端 | 1.5.5（分析基线） | 不修改；协议字段未变，理论兼容所有使用 `PunchHoleRequest/RelayResponse` 协商的官方客户端版本 |

## 2. 兼容矩阵

| 官方版本 | Hook 版本 | 状态 | 验证方式 | 备注 |
|---|---|---|---|---|
| 1.1.16 | 1.0.0 | **verified** | 实际编译（debug + release）+ 11 个 hook 单元测试 + 静态审计 16 项 + 10 个协议级端到端场景 + 真实 Go 管理端联调 | 生产可用 |
| 其他版本 | — | unknown | — | `inject.py apply` 无条目时拒绝执行（退出码 3），仅 `--allow-unknown` 产出的 candidate 可用于评估，不得发布 |

矩阵的唯一数据源是 `overlay/compatibility.json`，包含每个已验证版本的：

- `commit` / `submodules`：Git 提交锁定（`fetch-upstream.sh` 与 `inject.py` 均校验）；
- `pristine_sha256`：两个被修改官方文件在注入前的 SHA-256（防版本漂移/被篡改的镜像源）；
- `patch` + `patch_sha256`：经审查的 Git Patch；
- `hook_sha256`：`overlay/relay_hook.rs` 摘要（`verify.py` 校验注入副本一致）；
- `anchors`：结构注入所依赖的锚点（函数名/语句/守卫），供未知版本候选适配参考。

## 3. 注入范围白名单与审计

`overlay/verify.py audit` 对已注入源码树逐项审计（全部必须通过，退出码 0 才算通过）：

1. `src/lib.rs` 仅新增 `pub mod relay_hook;`（+1）；
2. `src/rendezvous_server.rs` 仅替换 2 条语句并加入 22 行 Hook 调用块（−2/+22），逐行比对 `git show HEAD:<file>` 与当前文件，任何不在白名单的行增删都会失败；
3. `get_relay_server` 函数体与官方 **逐字节一致**；
4. `src/hbbr.rs`、`src/relay_server.rs`、`src/main.rs`、`src/common.rs`、`src/peer.rs`、`src/database.rs`、`src/utils.rs`、`Cargo.toml`、`Cargo.lock` 零改动；
5. 子模块 `libs/hbb_common` 处于固定 commit 且无本地修改；
6. 变更文件集合 ⊆ `{src/lib.rs, src/rendezvous_server.rs, src/relay_hook.rs}`（`src/version.rs`、`db_v2.sqlite3` 为构建/运行产物，单独归类）；
7. Hook 标记块 `RRM_HOOK_BEGIN/END` 各恰好 2 处、`crate::relay_hook::select_relay(` 调用恰好 2 处；
8. 上游 HEAD 与矩阵条目 commit 一致。

## 4. 官方版本升级时最易变化的点与自动检测

| 变更类型 | 检测方式 | 失败表现 |
|---|---|---|
| 目标文件哈希变化（任何官方改动） | `inject.py` 对 `pristine_sha256` 校验 | 退出码 2 `pristine hash mismatch`，拒绝注入 |
| commit / 子模块漂移 | `fetch-upstream.sh`、`inject.py` 校验 `commit`/`submodules` | 明确报错并退出 |
| `handle_punch_hole_request` 中 `get_relay_server` 语句变化 | 锚点语句搜索（限函数花括号范围内） | `expected exactly one occurrence of anchor statement (0 found)`，自动回滚已做的修改 |
| `handle_tcp` RelayResponse 守卫语句变化 | 锚点语句 + 前置守卫行校验 | `RelayResponse call-site guard not found` |
| `lib.rs` 模块声明位置变化 | `mod version;` 行锚点 | `anchor 'mod version;' not found` |
| `get_relay_server` 函数体被修改或新增调用点 | `verify.py` 的 diff 审计 + 官方函数一致性检查 | 审计失败（exit 2），阻止构建 |
| 官方新增第三个中继选择调用点 | 代码审查步骤（`docs/upgrade.md` 清单）+ 审计脚本 `hook_call_sites == 2` 需随矩阵更新 | 需要人工扩展 Hook 调用点并更新矩阵 |
| 协议字段/语义变化 | 协议级兼容 harness（真实 hbbs + protobuf 假客户端）在升级流程中强制运行 | `upgrade.sh` 在候选阶段中止，生产不受影响 |

## 5. 不同升级对象的影响范围

| 变更内容 | 操作 | 是否需要重编译 hbbs |
|---|---|---|
| 调度算法 / 矩阵 / 规则 / 权重 | 修改 `config.yaml`（热更新）或升级 Go 外挂 | 否 |
| 管理页面 / API | 独立升级 `relay-manager` 镜像 | 否 |
| 新增/下线地区中继 | 部署官方 hbbr + 更新 `nodes` 与 `RELAY_SERVERS`（`.env`） | 否（`RELAY_SERVERS` 变化需重启 hbbs 容器） |
| 更新 GeoIP | 替换 MMDB 或 `POST /api/v1/geoip/update` | 否 |
| 官方客户端升级 | 验证协议兼容（官方协议未变则无需动作） | 否 |
| 官方 hbbr 升级 | 修改 `docker-compose.hbbr.yml` 镜像 tag，逐地区滚动重启 | 否 |
| 官方 hbbs 升级 | `./manage.sh upgrade`（拉源→注入→审计→测试→候选镜像→确认→健康检查→失败自动回滚） | 是（自动） |
| Hook 接口变化 | 仅修改 `overlay/relay_hook.rs`（必要时 `inject.py` 锚点与 `compatibility.json`） | 是 |

## 6. 兼容性不变量（任何升级不得破坏）

1. 官方协议字段、认证、密钥、SQLite schema、端口默认值不变；客户端与 hbbr 零修改。
2. `get_relay_server` 保持原样，作为唯一官方降级结果来源。
3. 一次会话只做一次外挂选择；结果仅通过官方消息字段传播。
4. 外挂不可用时 hbbs 行为与官方原版一致（关闭 Hook 时 manager 请求数实测为 0）。
5. `overlay/compatibility.json` 中状态为 `verified` 的上游版本必须同时具备：通过注入/审计/编译/hook 测试/协议 harness 的记录。
