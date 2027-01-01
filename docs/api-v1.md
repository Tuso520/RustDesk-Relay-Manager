# 本地 HTTP API v1

- 默认监听：`127.0.0.1:18080`（`server.listen`，禁止公网 IP 监听；修改需重启进程）。
- 编码：`application/json; charset=utf-8`（配置导出/导入为 YAML）。时间均为 UTC RFC3339。
- `api_version` 固定 `"1"`。向后兼容承诺：只新增字段/接口，不删除、不改名、不改语义。
- 通用错误格式：`{"error":{"code":"...","message":"..."}}`，HTTP 状态语义化（400/401/403/404/405/409/429/502 等）。
- 请求体上限：调度接口 4KB，管理接口 1MB（超限 → 413/400）。未知 JSON 字段一律拒绝（调度接口除外，保持前向兼容）。

## 0. 访问控制

| 平面 | 接口 | 认证 |
|---|---|---|
| 存活探针 | `GET /healthz`、`GET /readyz` | 无（不返回任何节点/配置数据） |
| 调度平面 | `POST /api/v1/relay/select` | 来源 IP 必须是回环或 `server.allowed_sources`；配置了 `RRM_HOOK_TOKEN`（或 `hook_token_file`）时还必须携带 `X-RRM-Token: <token>` 或 `Authorization: Bearer <token>`（常量时间比较）。失败：403 `forbidden_source` / 401 `invalid_token`。 |
| 认证接口 | `POST /api/v1/auth/login` | 无（按 IP 登录失败限流：5 次/5 分钟 → 锁 5 分钟，429 + `Retry-After`） |
| 管理平面 | `/api/v1/*` 其余接口 + 内嵌页面 | 会话 Cookie `rrm_session`（`HttpOnly; SameSite=Strict; Path=/`，HTTPS 时 `Secure`）。**所有非 GET 请求**还必须携带 `X-CSRF-Token`（登录/me/改密响应返回）且 `Origin`（如存在）与 Host 同源，否则 403 `invalid_csrf` / `invalid_origin`。 |

安全响应头（全部响应）：`X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy: no-referrer`、`Permissions-Policy`、严格 CSP（`default-src 'self'; script-src 'self'; style-src 'self'; ...`）；`/api/*` 一律 `Cache-Control: no-store`。

---

## 1. 调度平面

### `POST /api/v1/relay/select`

请求：

```json
{
  "source_ip": "203.0.113.10",
  "target_ip": "198.51.100.20",
  "request_id": "opaque-request-id"
}
```

- `source_ip` = 主控端（发起 PunchHoleRequest 的连接）来源 IP；`target_ip` = 被控端在 hbbs 注册的地址。均由 hbbs 连接层给出，客户端无法伪造。
- 支持 IPv4、IPv6、IPv4-mapped IPv6（服务端 `Unmap()` 规范化）。
- `request_id` 可选（≤128 字符）；官方协商该阶段没有可复用会话标识，由 Hook 生成不透明 ID，仅用于日志关联，不参与调度。

成功响应 `200`：

```json
{
  "api_version": "1",
  "status": "ok",
  "node_id": "sg-01",
  "relay": "rust-sg.mq1.cn:21117",
  "reason": "regional_priority"
}
```

降级响应（`200`，请求语义错误时为 `400`，响应体结构不变）：

```json
{ "api_version": "1", "status": "fallback", "reason": "no_available_node" }
```

`reason` 取值：

| reason | 含义 |
|---|---|
| `regional_priority` | 双方位置已知，综合评分最优 |
| `best_effort` | 至少一方位置未知，按综合评分最优（未知侧按 `unknown_country_cost`） |
| `default_node` | 双方位置均未知（或全部无效），选择 `scheduler.default_node` |
| `rule_match` | 命中 `force` 自定义规则 |
| `backup_node` | 无可用主节点，从 `backup` 节点中选出 |
| `no_available_node` | 无任何可用节点（禁用/维护/离线/未知）→ Hook 回退官方轮询 |
| `bad_request` / `invalid_ip` | 请求体非法/IP 非法（HTTP 400，Hook 视为失败并降级） |

评分（全部 0–100，越低越优，权重按和归一化）：

```
综合代价 = 地理代价 × Wg + 健康代价 × Wh + 节点配置代价 × Wn      （默认 70/20/10）
地理代价 = 0.6 × max(A侧区域代价, B侧区域代价) + 0.4 × 平均(A侧, B侧)
区域代价 = regional_cost[国家][节点] → regional_cost["*"][节点] → (同国: same_country_cost)
           → (同洲: same_region_cost) → default_region_cost ；未知国家 = unknown_country_cost
健康代价 = 状态基值(Online 0 / Degraded 55) + min(10, latency_ms/20) + max(0, 10 - 2×min(连续成功,5))
节点配置代价 = 100 - weight
并列规则：总分 → 默认节点优先 → priority 小者 → weight 大者 → node ID 字典序
备用节点：仅当所有非备用可用节点都不可用时才进入候选
```

### `GET /healthz` / `GET /readyz`

```json
{"status":"ok","service":"relay-manager","api_version":"1"}
{"status":"ready","geoip_available":false,"nodes":2}
```

`readyz` 在配置尚未加载时返回 503。GeoIP 不可用不影响 ready。

---

## 2. 认证

### `POST /api/v1/auth/login`

请求 `{"password":"..."}` → `200`：

```json
{ "ok": true, "csrf_token": "48位hex", "expires_at": "2027-01-01T12:00:00Z" }
```

同时下发 `Set-Cookie: rrm_session=...`。失败：401 `invalid_credentials`（统一文案，不区分原因）；429 `too_many_attempts`。

### `GET /api/v1/auth/me`

→ `{"authenticated":true,"username":"admin","csrf_token":"...","expires_at":"..."}`（页面刷新后恢复 CSRF）。

### `POST /api/v1/auth/logout`（需 CSRF）

销毁当前会话并清除 Cookie → `{"ok":true}`。

### `POST /api/v1/auth/password`（需 CSRF）

请求 `{"current_password":"...","new_password":"..."}`（新密码 ≥10 位）。成功 → 200，返回**新会话**的 `csrf_token`/`expires_at` 并重设 Cookie；所有其他会话失效。错误：400 `invalid_password` / `invalid_request`（弱密码）。

---

## 3. 系统状态与版本

### `GET /api/v1/status`

```json
{
  "status": "ok",
  "uptime_seconds": 3600,
  "manager": {"version":"1.0.0","commit":"abc1234","build_time":"2027-01-01T00:00:00Z","api_version":"1"},
  "api_version": "1",
  "config": {"path":"/etc/rrm/config.yaml","revision":"<sha256>","loaded_at":"...","last_reload_error":""},
  "nodes": {"total":2,"online":2,"degraded":0,"offline":0,"disabled":0,"maintenance":0,"unknown":0,"backup":0,"default_node":"sg-01"},
  "scheduler": {"strategy":"geo_weighted","weights":{"geography":70,"health":20,"node_weight":10},"default_node":"sg-01","rule_count":0},
  "select": {"total":10,"ok":9,"fallback":1,"fallback_reasons":{"no_available_node":1},
             "node_selections":{"sg-01":9},"latency_ms":{"p50":0.3,"p95":0.7,"p99":0.9,"avg":0.35,"max":1.2,"samples":10},"api_requests":42},
  "health": {"cycles":12,"last_cycle_ms":3.2,"last_cycle_at":"...","checks_total":24,"probes_in_flight":0,"last_cycle_duration_ms":3.2},
  "geoip": { "...": "同 GET /api/v1/geoip" },
  "version": { "...": "同 GET /api/v1/version" },
  "logging": {"file":"/var/lib/rrm/logs/relay-manager.log","dropped_writes":0,"active_file_size_bytes":1234},
  "process": {"rss_bytes":25000000,"rss_mb":23.84,"cpu_seconds":1.23,"goroutines":18}
}
```

`select.latency_ms` 基于最近 1024 个样本；统计均在内存中，重启清零。

### `GET /api/v1/version`

```json
{
  "manager": {"version":"1.0.0","commit":"abc1234","build_time":"...","api_version":"1"},
  "hook_version": "1.0.0",
  "overlay_version": "1.0.0",
  "hook_api_version": "1",
  "hbbs_version": "1.1.16",
  "hbbs_tag": "1.1.16",
  "hbbs_commit": "73523b31cfd25d77dee862e6fc9f5e1fb5e485ef",
  "hbbs_built_at": "2027-01-01T00:00:00Z",
  "hbbs_binary_sha256": "...",
  "built_at": "...",
  "compatibility_status": "verified",
  "versions_file": "/var/lib/rrm/versions.json"
}
```

版本元数据来自 `build/versions.json`（构建脚本写入，安装时复制到 `data/manager/versions.json`，由 `RRM_VERSIONS_FILE` 指定）；缺失时相应字段为空、`compatibility_status:"unknown"`。

### `GET /api/v1/logs?limit=100&level=info&component=scheduler&since=2027-01-01T00:00:00Z`

- `limit` 1–500（默认 100，越界 400）；`level` = debug|info|warn|error（最低级别，默认全部）；`component` = `[a-z0-9_-]{1,32}`；`since` = RFC3339 或 unix 秒。
- 返回内存环形缓冲区（默认 500 条，`logging.memory_entries`）中最新在前的条目：

```json
{"entries":[{"time":"...","level":"info","component":"health","message":"node health status changed","fields":{"node_id":"sg-01","status":"online","previous":"unknown","latency_ms":1.2}}],"count":1}
```

入口中的 IP 字段在写入时即按 `logging.anonymize_ip` 脱敏（`203.0.113.x`）。

---

## 4. 节点管理

节点对象（各接口通用）：

```json
{
  "id": "sg-01", "name": "新加坡中继", "address": "rust-sg.mq1.cn:21117",
  "country": "SG", "region": "AS", "city": "Singapore",
  "enabled": true, "weight": 100, "priority": 10, "backup": false, "maintenance": false, "description": "",
  "port": 21117, "default": true,
  "status": "online", "latency_ms": 1.25, "last_check": "...", "last_online": "...", "last_change": "...",
  "consecutive_failures": 0, "consecutive_successes": 5, "last_error": "", "selected_count": 9
}
```

- `status`：`online | degraded | offline | disabled | maintenance | unknown`（disabled/maintenance 为管理标记覆盖健康状态）。`latency_ms` 为管理端到节点的 TCP 建连耗时，**仅代表检测点可达性**。
- `port`、`default`、`status` 及之后字段为运行时派生，不可写入。

| 接口 | 说明 |
|---|---|
| `GET /api/v1/nodes` | `{"nodes":[Node,...]}`（配置顺序） |
| `POST /api/v1/nodes` | 新增。必填 `id`、`name`、`address`。`address` 可带端口；`port` 仅在地址未含端口时生效（冲突 400）。`enabled` 默认 true、`weight` 100、`priority` 10。`default:true` 同时设置 `scheduler.default_node`。成功 201 `{"node":Node,"revision":"..."}` |
| `PUT /api/v1/nodes/{id}` | 局部更新（仅传入字段生效，`id` 不可改）。支持 `default:true/false`（取消时清空默认节点）、`port` 改端口。成功 200 `{"node":Node,"revision":"..."}` |
| `DELETE /api/v1/nodes/{id}` | 删除节点，同时清理 `scheduler.default_node`、`regional_cost` 中该节点的列、引用该节点的规则。`{"ok":true,"revision":"..."}` |
| `POST /api/v1/nodes/{id}/check` | 立即探测一次（不等待周期），返回 `{"node":Node}`（含最新 `status`/`latency_ms`/`last_error`）。超时 `health.timeout_ms + 2s`。 |
| `GET /api/v1/nodes/export` | 同 `/api/v1/config/export`（脱敏 YAML 全量配置，含节点） |
| `POST /api/v1/nodes/import` | 同 `/api/v1/config/import`（YAML 全量导入，校验后热更新，保留管理员密码哈希） |

业务校验：ID `^[a-z0-9][a-z0-9._-]{0,31}$`；name ≤64 字符；country 为 ISO alpha-2 或空；region ≤16；weight 0–100；priority 0–1000；地址 host[:port]（IPv6 需方括号）、端口 1–65535、禁止 URL/路径/空白/控制字符。删除/禁用/维护只影响**新会话**分配，不中断已有连接（外挂不接触数据面）。

---

## 5. 配置管理

### `GET /api/v1/config`

```json
{"config": { "...": "完整配置对象（admin.password_hash 已移除，admin.session_ttl_minutes 保留）" },
 "revision": "sha256hex", "loaded_at": "...", "last_reload_error": "", "path": "/etc/rrm/config.yaml"}
```

`revision` 为当前生效配置文件内容的 SHA-256。配置结构见 `config/config.example.yaml` 与 `manager/internal/config`。

### `PUT /api/v1/config`

请求 `{"config": {...完整配置对象（来自 GET）...}, "revision": "<上次读取的 revision>"}`：

- 成功 200 `{"ok":true,"revision":"<新 revision>"}`；配置经完整校验 → 原子写盘 → 立即热生效。
- 校验失败 400 `invalid_config`（revision 与运行状态不变）。
- `revision` 不匹配（期间有人手动改文件或其他写请求）→ 409 `conflict`，需重新 GET 后重试。省略 `revision` 表示无条件覆盖（不推荐）。
- 载荷中的 `admin.password_hash` 一律忽略（保留现值）；修改密码请用 `/api/v1/auth/password`。`server.listen` 变更会被保存并提示需重启生效。
- 合法值语义：`weights` 三项全 0 视为“未配置”→ 恢复默认 70/20/10；`*_cost` 为 0 视为使用默认值；`health.degraded_after_failures` 0 视为 1；`geoip.auto_update`、`server.enabled`、`logging.anonymize_ip` 未出现时按 `true` 处理（YAML 省略与 JSON 省略一致）。

### `GET /api/v1/config/export`

返回 `application/x-yaml` 附件 `rrm-config.yaml`（脱敏配置，YAML 带注释丢失属正常）。

### `POST /api/v1/config/import`

请求体为 YAML 文本（`config.Parse` 严格校验）。成功 200 `{"ok":true,"revision":"...","nodes":N}`；保留当前 `admin.password_hash`；失败 400 `invalid_config`。导入前建议先 export 备份。

### `POST /api/v1/scheduler/test`

模拟调度（**不写入生产统计与调度日志**）：

请求（任一侧可用 IP 或国家代码，国家优先）：

```json
{"source_ip":"203.0.113.10","target_ip":"198.51.100.20","source_country":"TH","target_country":"VN"}
```

响应：

```json
{
  "status": "ok", "node_id": "sg-01", "relay": "rust-sg.mq1.cn:21117", "reason": "regional_priority",
  "source": {"country":"TH","lookup_source":"input"},
  "target": {"country":"VN","lookup_source":"input"},
  "scores": [
    {"node_id":"sg-01","eligible":true,"source_cost":25,"target_cost":25,"geo_cost":25,"health_cost":0,"config_cost":0,"total":17.5,"backup":false},
    {"node_id":"my-01","eligible":true,"source_cost":20,"target_cost":35,"geo_cost":32,"health_cost":0,"config_cost":0,"total":22.4,"backup":false}
  ],
  "weights": {"geography":70,"health":20,"node_weight":10},
  "duration_ms": 0.08, "geoip_available": true
}
```

`scores` 按可用优先、总分升序、ID 升序排列；被排除节点带 `excluded_reason`（disabled/maintenance/offline/unknown）。`lookup_source` ∈ `input | override | cache | mmdb | non_public | no_database | not_found | missing`。缺少任一输入 → 400。

---

## 6. GeoIP 管理

### `GET /api/v1/geoip`

```json
{
  "path": "/var/lib/rrm/GeoLite2-Country.mmdb", "available": true,
  "database_type": "GeoLite2-Country", "build_epoch": 1767225600, "ip_version": 6, "node_count": 600000,
  "file_size": 7123456, "sha256": "...", "loaded_at": "...", "last_error": "",
  "overrides": 1,
  "cache": {"size":10,"capacity":4096,"hits":9,"misses":1,"evictions":0,"expirations":0,"hit_rate":0.9,"ttl_seconds":3600},
  "auto_update": true, "update_url_configured": true, "updating": false,
  "last_update_attempt": "...", "last_update_success": "...", "last_update_error": ""
}
```

### `POST /api/v1/geoip/update`

同步执行下载 → 校验 → 原子替换 → 热加载（超时 `update_timeout_seconds + 5s`）。成功 200 `{"ok":true,"status":{...}}`；失败 502 `{"error":{"code":"geoip_update_failed","message":"..."}}`，**旧库继续生效**。下载地址：`geoip.update_url`（支持 `${RRM_GEOIP_LICENSE_KEY}` 占位符，由环境变量替换，绝不回显/落盘；支持 `${YYYY-MM}` 占位符＝当前 UTC 月份，用于 DB-IP Lite 等月更免费库，遇 404 自动回退最多前 3 个月）或留空使用 MaxMind 默认直链（需 license key 环境变量）。支持 `.mmdb` 直链或 gzip 压缩内容。

---

## 7. 附录：curl 快速示例

```bash
# 调度（带令牌）
curl -s -X POST http://127.0.0.1:18080/api/v1/relay/select \
  -H 'Content-Type: application/json' -H "X-RRM-Token: $RRM_HOOK_TOKEN" \
  -d '{"source_ip":"127.0.0.1","target_ip":"127.0.0.2","request_id":"demo"}'

# 登录并保存会话
curl -s -c /tmp/rrm.cookies -H 'Content-Type: application/json' \
  -d '{"password":"<admin password>"}' http://127.0.0.1:18080/api/v1/auth/login
CSRF=$(python3 -c 'import json;print(json.load(open("/dev/stdin"))["csrf_token"])' < <(curl -s -b /tmp/rrm.cookies http://127.0.0.1:18080/api/v1/auth/me))

# 查看状态 / 模拟调度
curl -s -b /tmp/rrm.cookies http://127.0.0.1:18080/api/v1/status | python3 -m json.tool
curl -s -b /tmp/rrm.cookies -H "X-CSRF-Token: $CSRF" -H 'Content-Type: application/json' \
  -d '{"source_country":"TH","target_country":"VN"}' http://127.0.0.1:18080/api/v1/scheduler/test | python3 -m json.tool
```
