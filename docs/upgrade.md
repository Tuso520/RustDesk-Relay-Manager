# 官方升级适配手册

本手册覆盖两条升级线：**Go 外挂/管理页面独立升级**（不重编 hbbs）与**官方 hbbs 版本升级**（Overlay 自动适配）。

## 1. 版本检查

```bash
./manage.sh check-update          # 或 python3 scripts/check-update.py --json
```

- 退出码 `0`：GitHub 最新稳定 Release 已在 `overlay/compatibility.json` 中且状态 `verified`，无需动作。
- 退出码 `2`：存在更新的官方版本（或该版本状态非 verified），需要走下面的适配流程。
- 退出码 `1`：网络/API 错误。

CI 中 `.github/workflows/upstream-check.yml` 每日自动检查，发现新版本时自动创建 issue（不自动发布）。

## 2. 自动升级流程（已验证版本 / 常规升级）

```bash
./manage.sh upgrade --version 1.1.16        # 省略 --version 取最新稳定 Release
```

`scripts/upgrade.sh` 严格执行：

1. **备份**：`scripts/backup.sh --label pre-upgrade`。
2. **候选构建**（`scripts/build.sh --version X`）：
   - `scripts/fetch-upstream.sh` 拉取官方固定 tag 的干净源码（含固定子模块）并校验 commit/submodule；
   - `overlay/inject.py apply`：优先 `git apply` 审查过的 `patches/<ver>.patch`，失败则用锚点结构注入，并做注入后自检，任何失败自动回滚源码；
   - `overlay/verify.py audit`：白名单/diff 逐行/官方函数一致性/子模块审计，失败即中止；
   - `cargo test --lib relay_hook --locked`：Hook 单元测试；
   - `cargo build --release --bin hbbs --locked` → `build/hbbs` + `build/versions.json`。
3. **全量测试**（`scripts/test.sh --perf`）：Go 单测（`-race`）、Python 工具测试、黑盒集成/故障测试、性能套件、Rust Hook 测试、**协议级兼容 harness（真实候选 hbbs + 假客户端 + 外挂）**。任一失败 → 终止，生产零改动。
4. **候选镜像**：`docker build -f deploy/Dockerfile.hbbs`（容器内重新拉源、校验 commit、注入、审计、Hook 测试、编译，完全可复现），标签 `rrm-hbbs:<ver>-hook<hookver>`；更新 `data/manager/versions.json`。
5. **管理员确认**：默认交互确认后才切换生产（`--yes` 可跳过确认，仅供自动化/演练；脚本仍先完成全部测试）。切换前 `.env` 记录 `RRM_HBBS_IMAGE_PREVIOUS`。
6. **切换与健康检查**：仅重创建 `hbbs` 容器 → 检查容器运行、`:21116` 可连、manager `/healthz` OK。
7. **失败自动回滚**：任一健康检查失败 → 恢复 `.env` 旧镜像并重创建 hbbs → 记录到 `backups/upgrade-history.log` 并以非零退出。

手动回滚：`./manage.sh rollback`（恢复上一镜像，同样健康检查并记录）。

> 生产升级默认需要管理员确认，不允许检测到新版本后未经确认直接覆盖生产服务。

## 3. 未知版本的适配流程（维护者）

当 `check-update.py` 报 `2` 且矩阵中无该版本条目时：

```bash
./scripts/fetch-upstream.sh --version 1.2.3
UP=upstream/rustdesk-server-1.2.3

# 1) 审计官方差异：中继选择相关文件与上一个已验证版本对比
git -C "$UP" log -1 --format='%H %ci'
diff -u upstream/rustdesk-server-1.1.16/src/rendezvous_server.rs "$UP/src/rendezvous_server.rs" | head -200
grep -n "get_relay_server\|relay_servers0\|local_ip" "$UP/src/rendezvous_server.rs"

# 2) 检查锚点（函数名、语句、字段名是否变化）
grep -n "let mut relay_server = self.get_relay_server" "$UP/src/rendezvous_server.rs"
grep -n "rr.relay_server = self.get_relay_server" "$UP/src/rendezvous_server.rs"
grep -n "^mod version;" "$UP/src/lib.rs"

# 3) 生成候选（未验证，仅用于评估）
python3 overlay/inject.py apply --upstream "$UP" --allow-unknown --json --report /tmp/candidate.json

# 4) 若锚点失效：只修改 overlay/relay_hook.rs 或 inject.py 的锚点常量 / patches，不直接改上游文件
#    新补丁用 `git -C "$UP" diff -- src/lib.rs src/rendezvous_server.rs > overlay/patches/1.2.3.patch` 生成
# 5) 实际编译 + hook 测试 + 协议级验证
(cd "$UP" && cargo test --lib relay_hook --locked && cargo build --release --bin hbbs --locked)
./scripts/build.sh --version 1.2.3   # 若矩阵仍无条目会拒绝；验证期间可用 build.sh 的环境变量或先补矩阵条目

# 6) 通过后把条目写入 overlay/compatibility.json：
#    version/tag/commit/submodules/pristine_sha256/patch_sha256/hook_sha256/status=verified/verified_with
```

审查要点（必须人工确认）：

- `get_relay_server` 签名与语义是否变化；是否出现**新的真实调用点**（`grep -n "get_relay_server(" src/rendezvous_server.rs`，排除定义与 `test-geo`）；若有，需在对应异步上下文增加同款 Hook 调用块并更新 `verify.py` 的 `EXPECTED_STATS` 与白名单；
- `handle_punch_hole_request` 的 `addr`/`peer_addr`/`relay_server` 语义是否变化（尤其 WS 的 `X-Real-IP` 处理、LAN 逻辑）；
- `relay_servers0` / `inner.local_ip` 字段类型是否变化（Hook 参数）；
- 官方是否新增运行时配置接口可替代静态 `-r`（若可可靠复用以同步节点清单，可重新评估降级策略）；
- 协议 proto（`libs/hbb_common/protos/rendezvous.proto`）是否变化（影响 `tests/compatibility/harness`）；
- `Cargo.lock` 是否新增依赖（Hook 原则上不新增 crate；若必须新增，记录理由与许可证）。

**禁止**：固定行号插桩、大范围正则替换、整文件覆盖、无视函数签名变化、跳过测试生成镜像、把编译成功当运行兼容、自动接受未验证补丁。

## 4. 适配失败时的处理

| 失败阶段 | 表现 | 处理 |
|---|---|---|
| 拉取/校验 | `fetch-upstream.sh` 报 commit/submodule mismatch | 检查 tag 是否被移动或镜像源异常，重新拉取；不得绕过校验 |
| 注入 | `inject.py` 报锚点缺失/重复/哈希不匹配（退出码 2/3/4），源码已回滚 | 按 §3 审查差异并更新补丁/锚点或矩阵；禁止直接改 `upstream/` 绕过 |
| 审计 | `verify.py audit` FAIL，报告在 `build/reports/verify-<ver>.json` | 查看失败检查项（超范围修改、官方函数被改、白名单外文件）并修正 Overlay |
| 编译 | `cargo build` 失败 | 查看官方依赖/工具链变化（`rust-toolchain` 版本）；只改 Overlay 层 |
| Hook 测试 | `cargo test --lib relay_hook` 失败 | 修复 `overlay/relay_hook.rs` 后重新注入（幂等） |
| 协议 harness | 场景 FAIL（`build/reports/compatibility.log`） | 按场景名定位：协商字段/回退行为变化；必要时适配 `relay_hook.rs` 或重新评估调用点 |
| 生产切换 | 自动回滚已执行 | 查看 `./manage.sh logs hbbs` 与 `backups/upgrade-history.log`，修复后重试；生产保持上一可用版本 |

## 5. 独立升级 Go 外挂

管理页面/调度算法/API（保持 v1 兼容）变更无需触碰 hbbs：

```bash
# 修改 manager/ 代码后
./scripts/build.sh --manager-only
./scripts/test.sh --unit
# 构建并替换容器镜像（compose 仅重创建 relay-manager）
docker build -f deploy/Dockerfile.manager --build-arg VERSION=1.0.1 -t rrm-manager:1.0.1 .
./manage.sh stop relay-manager 2>/dev/null || true
# 更新 .env: RRM_MANAGER_IMAGE=rrm-manager:1.0.1（保留旧值便于回退）
# 把新版本写入 data/manager/versions.json（如版本号变化）
./manage.sh start relay-manager
./manage.sh status
```

API v1 兼容规则：只新增字段/接口；`select` 响应字段不删除；`status` 值集合扩展需同步 `docs/api-v1.md` 与 Hook 的兼容判断（Hook 对未知 `status` 视为非法并降级，因此新增状态值必须仅用于 v1 之外的新路径，或先升级 Hook 再启用）。

## 6. 升级检查清单（发布前）

- [ ] `overlay/compatibility.json` 条目完整（commit、submodule、pristine/patch/hook 哈希）
- [ ] `verify.py audit` 全部通过（`build/reports/verify-*.json`）
- [ ] `scripts/test.sh --perf` 全部通过（含协议级 harness）
- [ ] 镜像使用明确 tag，不含 latest；`docker images` 记录 digest
- [ ] 备份可用、回滚命令已验证（`backups/upgrade-history.log`）
- [ ] 文档同步：`docs/compatibility.md`、`docs/upstream-analysis.md`、`CHANGELOG.md`
