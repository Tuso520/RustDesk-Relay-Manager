# 故障排查手册

## 1. 快速定位

```bash
./manage.sh status                                   # 容器、API、hbbs 端口、当前镜像
./manage.sh logs relay-manager --tail 200            # manager 结构化 JSON 日志
./manage.sh logs hbbs --tail 200                     # hbbs 官方日志（含 rrm hook 告警）
./manage.sh logs hbbs --tail 500 | grep 'rrm hook'   # Hook 降级/熔断/非法应答告警
```

管理页面「运行日志」可筛选 level/component；`GET /api/v1/logs?level=warn` 看内存缓冲最近事件。

## 2. 常见问题

### 2.1 客户端总是拿到官方轮询的中继（智能调度未生效）

按顺序检查：

1. `./manage.sh status` 中 `hook enabled` 是否为 1；`.env` 的 `RRM_HOOK_ENABLED`；容器 env：`docker exec rrm-hbbs env | grep RRM_HOOK`。
2. `./manage.sh logs hbbs | grep 'rrm hook'`：
   - `rrm hook v1.0.0 disabled` → 被显式关闭；
   - `rrm hook disabled: invalid endpoint` → `RRM_HOOK_ENDPOINT` 格式错误；
   - `circuit opened after repeated failures` → 外挂不可达或持续失败（继续看下一条）；
   - `manager request timed out` → manager 响应超过 30ms（查看 manager 负载/日志）；
   - `manager returned a relay outside the trusted list` → manager 返回的地址不在 `RELAY_SERVERS`（白名单）；核对 `.env` 的 `RELAY_SERVERS` 与 `config.yaml` 节点 `address` 是否完全一致（含端口，规范化后比较，默认端口 21117 可省略）；
   - `manager reported fallback` → manager 正常但没有可用节点（看节点状态）。
3. manager 侧：`curl -s -H "X-RRM-Token: $(grep ^RRM_HOOK_TOKEN .env | cut -d= -f2)" -H 'Content-Type: application/json' -d '{"source_ip":"127.0.0.1","target_ip":"127.0.0.2","request_id":"debug"}' http://127.0.0.1:18080/api/v1/relay/select`。
   - `401 invalid_token` → `.env` 的 `RRM_HOOK_TOKEN` 与 manager 环境不一致（重创建两个容器：`./manage.sh restart`）。
   - `fallback/no_available_node` → 所有节点不是 online/degraded（检查节点页状态、延迟、`last_error`）。
4. 节点状态 `unknown` 长时间不变 → 健康检测未运行或周期过大；`status.health.cycles` 应持续增长。
5. **客户端手工配置了中继服务器**（`relay-server` 选项）：官方客户端优先级更高，会覆盖服务端调度——清空该设置，中继留空。
6. 客户端与服务端在同一内网或 NAT 允许 P2P 时会直接打洞，**不经过中继**，属正常（保持官方 P2P 优先）。

### 2.2 节点离线误判 / 频繁抖动

- 状态机：连续 `failure_threshold`（默认 3）× `interval_seconds`（默认 5s）次失败才 Offline；连续 1 次失败先 Degraded；恢复需 `recovery_threshold`（默认 2）次成功。离线识别约 15–17s（目标 ≤20s），恢复约 10–12s（目标 ≤15s）。
- 延迟超过 `degraded_latency_ms`（默认 500ms）会被标记 Degraded（仍可选但代价更高），可在「系统设置」调整或设 0 关闭。
- 检测只测 TCP 建连；**不代表中继协议/密钥/客户端连接正常**。中继端口 21117 未监听、防火墙拦截、DNS 解析失败都会 `last_error` 中体现（`dns: ...` / `tcp: ...` / `blocked: ...`）。
- `blocked: target address is not permitted` → 目标解析到链路本地/组播/未指定地址或命中 `deny_cidrs`；LAN 节点若为 169.254.x.x 需 `health.allow_link_local: true`（明确知情）。

### 2.3 管理页面无法登录 / 忘记密码

- 429：触发登录限流（5 次失败锁 5 分钟）——等待或重启 manager 容器（内存计时清零），或从本机 `./manage.sh set-password`。
- 忘记初始密码：`./manage.sh admin-password`（提示从日志查找）；已丢失则 `./manage.sh set-password` 重置（停 manager → 删除配置中 `password_hash` → 环境变量引导 → 校验后移除明文）。
- 登录后立刻 401：会话过期（`session_ttl_minutes`）或密码被修改（其他会话全部失效）→ 重新登录。
- 403 `invalid_csrf`：用旧页面/旧 CSRF 提交 → 刷新页面（`/auth/me` 获取新 CSRF）。
- 403 `forbidden_source`（调度接口）：请求来源不是回环且未在 `server.allowed_sources`；若 hbbs 与 manager 不在同一网络命名空间，使用 `host` 网络或把来源网段加入 `allowed_sources` 并配置 `RRM_HOOK_TOKEN`。

### 2.4 配置修改未生效 / 409 冲突

- 文件热更新周期 1s（实测 ~1s）；`server.listen` 变更需重启进程；`RELAY_SERVERS`/Hook 参数需 `./manage.sh restart hbbs`。
- 校验失败：`GET /api/v1/config` 的 `last_reload_error` 给出原因（YAML 语法、未知字段、越界值、引用不存在节点等），上一有效配置继续运行。
- 409 conflict：外部在 1 秒窗口内改了合法配置或其他管理端先写入 → 重新读取后重试（Web 页面刷新即可）。
- 手动把文件改坏后的恢复：直接通过 Web/API 保存一次合法配置即可覆盖修复（校验保护写盘）。也可用 `relay-manager -config config/config.yaml -check-config` 预检。

### 2.5 GeoIP 相关问题

- `geoip.available=false`：库文件缺失/损坏/路径不对；看 `geoip.last_error` 与 `./manage.sh logs relay-manager | grep geoip`。此时调度仍工作（未知国家→默认策略：双方未知选 `default_node`）。
- 手动更新失败（502）：未配置 `update_url` 且未设置 `RRM_GEOIP_LICENSE_KEY`（`geoip update_url is not configured and RRM_GEOIP_LICENSE_KEY is not set`）；下载地址 404/超时；下载内容不是合法 MMDB（`downloaded database failed validation`）。旧库保持不变。
- 手工替换数据库后未生效：确认是**原子替换**（同目录 `mv`，新 inode），3 秒内自动加载；原地 `>` 截断写会破坏已映射的旧文件，需要重启 manager。
- 私有/回环 IP 永远返回未知（不查库）；需要为内网网段指定国家请用 `geoip.overrides`（最长前缀优先）。

### 2.6 中继量/性能

- 需要更高调度吞吐：manager 是无状态内存计算，单实例实测 ~24,800 req/s（8 并发，P95 0.59ms，100 节点，Apple arm64 笔记本）；瓶颈通常在 hbbs 自身连接处理而非本外挂。
- `select.latency_ms.p95` 升高：检查 CPU 争用/节点数/是否刚变更配置（克隆+序列化仅写路径）；Go 外挂可独立扩容镜像资源。

### 2.7 升级 / 回滚

- `check-update.py` 退出码 2 是新版本提示，不是故障。
- 升级失败看终端输出与 `backups/upgrade-history.log`；自动回滚后生产仍是上一镜像。手动回滚：`./manage.sh rollback`。
- 注入失败信息：`pristine hash mismatch`（上游源码/版本不符）、`anchor ... not found`（函数形态变化，需适配）、`partially injected`（源码树被手动改过，重新 `fetch-upstream.sh --force` 获取干净源码）。
- Docker 构建 `Dockerfile.hbbs` 失败时先看是否为网络（GitHub/crates.io）或 `UPSTREAM_COMMIT` 不匹配。

### 2.8 端口 / 防火墙

- hbbs 使用 host 网络，监听 21115(tcp)/21116(tcp+udp)/21118(tcp/ws)；如启用了主服务器本地 hbbr 还需 21117/21119。
- manager 只监听 127.0.0.1:18080。**不要**把它改成 `0.0.0.0` 暴露公网（`listen` 校验会拒绝公网 IP；容器内 host 网络下回环与 hbbs 共享，无需对外监听）。
- `migrate` 后旧官方 compose 项目可能自动重启旧容器抢占端口：先停用旧项目或 `docker update --restart=no <旧容器>`。

### 2.9 诊断信息采集（提交 issue 时附带）

```bash
./manage.sh status > /tmp/rrm-diag.txt 2>&1
curl -s http://127.0.0.1:18080/readyz >> /tmp/rrm-diag.txt
./manage.sh logs relay-manager --tail 300 >> /tmp/rrm-diag.txt 2>&1
./manage.sh logs hbbs --tail 300 >> /tmp/rrm-diag.txt 2>&1
python3 -c 'import json;print(json.dumps(json.load(open("build/reports/verify-audit.json")),indent=2))' >> /tmp/rrm-diag.txt 2>/dev/null
# 注意：日志已对客户端 IP 脱敏；发送前仍请人工检查 .env / 密钥 / 私有拓扑信息
```
