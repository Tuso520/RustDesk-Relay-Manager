# 上游源码分析（RustDesk Server OSS 1.1.16）

本文档记录对本项目分析时官方稳定版本的真实源码核查结果。所有行号、函数名与调用链均来自实际签出的源码树：

| 组件 | 版本 | Commit | 位置 |
|---|---|---|---|
| rustdesk-server（hbbs / hbbr） | 1.1.16（2026-07-20 发布，分析时最新稳定版） | `73523b31cfd25d77dee862e6fc9f5e1fb5e485ef` | `upstream/rustdesk-server-1.1.16/`（`scripts/fetch-upstream.sh` 获取） |
| hbb_common 子模块 | — | `83419b6549636ee39dacef7776c473f5802e08d6` | `libs/hbb_common/` |
| rustdesk 客户端（仅用于分析协商行为，不修改） | 1.5.5（2026-12-08） | `c8fcee54fa301850cbe22190e0c2dc38ba4f67bf` | 稀疏检出 `src/`，未纳入仓库 |

> 说明：需求要求“开发前必须获取官方当前稳定版本源码并分析实际实现”。本节结论全部经过源码阅读与真实编译/协议级测试验证（见 `docs/test-report.md`）。

---

## 1. 官方 hbbs 中继选择实现

### 1.1 唯一的中继选择函数

`src/rendezvous_server.rs:919-927`（1.1.16）：

```rust
fn get_relay_server(&self, _pa: IpAddr, _pb: IpAddr) -> String {
    if self.relay_servers.is_empty() {
        return "".to_owned();
    } else if self.relay_servers.len() == 1 {
        return self.relay_servers[0].clone();
    }
    let i = ROTATION_RELAY_SERVER.fetch_add(1, Ordering::SeqCst) % self.relay_servers.len();
    self.relay_servers[i].clone()
}
```

- 两个 IP 参数在官方实现中被忽略（前缀下划线 `_pa`、`_pb`），官方策略只是**轮询**。
- 中继列表来自启动参数 `-r/--relay-servers`（逗号分隔，`get_servers()` 启动时逐个 DNS 解析过滤，`src/common.rs:45`）。
- `relay_servers0` 保存配置的完整列表；`relay_servers` 是运行列表。`io_loop` 中每 `CHECK_RELAY_TIMEOUT = 3000ms`（`rendezvous_server.rs:61`）触发 `check_relay_servers()`（`rendezvous_server.rs:1267-1292`），对 `relay_servers0` 做 TCP 连接探测，将**可达子集**通过 `Data::RelayServers` 写回 `relay_servers`（仅当子集非空）。这是官方已有的节点健康机制。
- `get_relay_server` 是**同步函数**，调用点在异步任务上下文中。

### 1.2 全部调用位置（全仓库 grep 核实）

| # | 位置 | 上下文 | 参数 | 说明 |
|---|---|---|---|---|
| 1 | `rendezvous_server.rs:730` | `RendezvousServer::handle_punch_hole_request()`（async，由 TCP/WS 每连接 spawned task 调用） | `addr.ip()`（主控端 A 的 TCP/WS 来源地址）、`peer_addr.ip()`（被控端 B 在 PeerMap 注册的地址） | **主路径**：PunchHole / FetchLocalAddr 的 `relay_server` 字段，一次会话只计算一次 |
| 2 | `rendezvous_server.rs:521` | `RendezvousServer::handle_tcp()` 的 `RelayResponse` 分支（async，同一 per-connection task） | `addr.ip()`（RelayResponse 发送方）、`addr_b.ip()`（`AddrMangle::decode(rr.socket_addr)` 得到的对端） | **仅 `--mask` 局域网模式**：`rr.relay_server == self.inner.local_ip` 时由服务端重新选公网中继 |
| 3 | `rendezvous_server.rs:1081,1084` | `check_cmd()` 的 `test-geo` 管理控制台命令（监听 `port-1`，仅回环可连） | 命令行输入 | 运维诊断命令，不参与真实会话 |

`handle_udp_punch_hole_request()`（`:866`）在 1.1.16 中**没有调用点**——`handle_udp` 对 `PunchHoleRequest` 显式忽略（`:427-430` 注释：UDP PunchHoleRequest is intentionally unsupported；客户端走 TCP/WS）。

### 1.3 协商路径全貌（hbbs 1.1.16 + 客户端 1.5.5 交叉核对）

**路径 A：客户端 A（主控）→ `PunchHoleRequest`（TCP 21116 或 WS 21118）**

```
A ──TCP/WS──▶ hbbs: handle_tcp() PunchHoleRequest
                 └─ handle_tcp_punch_hole_request() → handle_punch_hole_request()   [:674-782]
                      ├─ key 校验（-k 非空时 ph.licence_key 必须相等）                   [:682-690]
                      ├─ pm.get(B)：离线返回 PunchHoleResponse{OFFLINE}                  [:697-709]
                      ├─ relay_server = get_relay_server(addr.ip(), peer_addr.ip())      [:730]  ◀── 中继选择点 #1
                      ├─ ALWAYS_USE_RELAY 或跨 LAN 时：强制 SYMMETRIC；B 在 LAN 时 relay=local_ip [:731-737]
                      ├─ 同内网（同 IP 或双方 LAN，非 ws）→ FetchLocalAddr{socket_addr:A, relay_server}
                      └─ 否则 → PunchHole{socket_addr:A, nat_type, relay_server} 经 UDP 发给 B [:759-772]

B ──收到 PunchHole/FetchLocalAddr──▶ 客户端 rendezvous_mediator.rs:1163
     relay_server = get_relay_server(ph.relay_server)   // 客户端手工配置 relay-server 优先，否则用服务端下发的
     ├─ 需要中继（SYMMETRIC/NAT 判定/强制）→ RelayResponse{relay_server, uuid, id:B} 经 TCP 发给 hbbs
     └─ 否则 → PunchHoleSent{relay_server, socket_addr:A, ...} 经 TCP 发给 hbbs

hbbs: handle_tcp() PunchHoleSent → handle_hole_sent()  [:608-639]
     → PunchHoleResponse{socket_addr:B, pk, relay_server: phs.relay_server} 发回 A   [:622-637]
```

- 路径 A 中，被控端 B 在 `PunchHole`/`FetchLocalAddr` 收到 `relay_server`，并在 `PunchHoleSent`/`RelayResponse` 中**原样回传**，hbbs 再把它放进 `PunchHoleResponse` 送给 A。因此 **A、B 拿到的是同一次 `get_relay_server` 计算出的同一个值**——会话一致性由官方协议天然保证，无需外挂缓存或会话表。
- 若 `PunchHoleSent` 触发中继：B 在 `RelayResponse`（`initiate=true`）中携带自己使用的 `relay_server`；hbbs `handle_tcp` 的 `RelayResponse` 分支（`:507-526`）默认**不改写**非空 `relay_server`（除 LAN 两个特例），仅清空 `socket_addr`、补充 `pk`，转发给 A。A 收到后连接 `rr.relay_server`。所以该路径的 relay 同样来自 #1 的选择结果。

**路径 B：`RequestRelay`（A/B 任一方向主动请求中继配对，`client.rs:1792-1851`）**

```
A ──▶ hbbs: RequestRelay{id:B, uuid, relay_server}      handle_tcp :493-506
        hbbs 填入 socket_addr=A，转发给 B（UDP / tcp_punch sink）
B ──▶ handle_request_relay()（rendezvous_mediator.rs:709）→ create_relay(initiate=false)
        → RelayResponse{socket_addr:A, uuid, relay_server: ""} 发回 hbbs
hbbs: RelayResponse 分支 → 转发给 A（relay_server 为空，不改写）
A 连接其本地持有的 relay_server（来自路径 A 的 PunchHoleResponse）
```

- 该路径**不调用** `get_relay_server`；A 使用的 relay_server 来自此前路径 A 的下发值。

**路径 C：LAN / `--mask` 特例**

- `inner.local_ip` 仅在 `--mask` 配置时非空（`:119-129`）。
- 若 `peer_is_lan`：`relay_server = local_ip`（`:732-735`）。
- `RelayResponse` 分支：若 `is_lan(addr_b)` → `local_ip`；否则若 `rr.relay_server == local_ip` → **调用 `get_relay_server`（选择点 #2）** 换成公网中继。

**路径 D：WebSocket（端口 21118）**

- `handle_listener_inner`（`:1144-1193`）在 WS 握手回调里用 `X-Real-IP`/`X-Forwarded-For` 覆盖 `addr`（仅当部署方在前面放了可信反代并注入该头，官方行为），随后进入同一 `handle_tcp()` 流程。中继选择点与 TCP 完全共用。

### 1.4 其它核查项

| 检查项 | 结论（1.1.16 源码） |
|---|---|
| 密钥 / 认证 | `get_server_sk()`：`-k` 为空/`-`/`_` 时读取或生成 `id_ed25519`，公钥写入 `id_ed25519.pub`；`handle_punch_hole_request` 仅比较 `ph.licence_key == key`；`RegisterPk` 存 `pk`，`get_pk` 用私钥签名 `IdPk`。**补丁不触碰任何认证路径**。 |
| 数据库 | SQLite `db_v2.sqlite3`（`DB_URL` 可覆盖），仅 `peer` 表（`peer.rs` / `database.rs`）。补丁不修改 schema。 |
| 客户端手工指定中继优先级 | 客户端 `rendezvous_mediator.rs:1375-1384`：`Config::get_option("relay-server")` 非空时**覆盖**服务端下发值；因此“客户端手工指定中继”天然优先于任何服务端调度（包括本外挂），官方行为保持不变。 |
| 局域网优先 / P2P | 同内网走 `FetchLocalAddr/LocalAddr`；非对称 NAT 才强制中继；`ALWAYS_USE_RELAY=Y` 可由运维强制；本外挂只影响 `relay_server` 字符串，不改变 `nat_type`、`socket_addr`、`is_local` 等字段，**P2P 打洞路径与优先级完全保留**。 |
| 运行时接口 | 控制台：`listener2` 绑定 `port-1`（默认 21114），仅回环可连，`check_cmd()` 支持 `relay-servers(rs) <list>`（写 `Data::RelayServers0`，热替换基线列表）、`always-use-relay`、`test-geo` 等。`rs` 会持久改变 `relay_servers0` 并影响官方降级清单，因此本项目**默认不调用**，只在文档中说明。 |
| hbbr | `src/relay_server.rs` 独立二进制（`hbbr.rs`），只做 uuid 配对与流量转发；**完全未改动**。 |
| 客户端连接协议 | `protos/rendezvous.proto`：`PunchHoleRequest / PunchHole / PunchHoleSent / PunchHoleResponse / FetchLocalAddr / LocalAddr / RequestRelay / RelayResponse`，补丁不改协议字段与语义。 |

---

## 2. 关键问题逐条回答（需求 §06）

### 2.1 是否存在无需修改源码的官方接口？

**否。** 现有官方接口均无法实现“按双方 IP 选择中继”：

- `-r relay-servers`：启动静态列表，轮询分配（`get_relay_server` 忽略 IP）。
- 控制台 `rs <list>`：只能替换整个列表，无双方 IP 感知，且会改写官方降级基线。
- 没有 HTTP / RPC 接口暴露中继选择；`test-geo` 只是打印 `get_relay_server` 结果的诊断命令。
- 客户端 `relay-server` 选项是客户端侧行为，不可由服务端集中管理。

因此必须做最小源码适配，且适配点只能是 `get_relay_server` 的两个真实调用点。

### 2.2 最小必要源码适配位置

- 新增 `src/relay_hook.rs`（独立模块，经 `src/lib.rs` 增加 `pub mod relay_hook;`）。
- `src/rendezvous_server.rs` 两处调用点改为：先求官方结果 `official_relay = self.get_relay_server(...)`，再 `await crate::relay_hook::select_relay(official_relay, pa, pb, self.relay_servers0.as_slice(), &self.inner.local_ip)`。
- **`get_relay_server` 函数体逐字节保持官方原样**（`verify.py` 审计项 `official_get_relay_server_unchanged`），并始终作为降级返回值。
- 修改总计 2 个官方文件、+22/−2 行（见 `overlay/patches/1.1.16.patch`），无整文件覆盖、无行号定位。

### 2.3 能否在中继协商中拿到双方可信公网出口 IP？

**能，且只有此处最可信：**

- `addr`（主控端）来自 TCP/WS 实际连接的 `SocketAddr`；WS 场景若管理员在反代注入了 `X-Real-IP`/`X-Forwarded-For`，官方已在此处采用（`rendezvous_server.rs:1157-1166`），这正是“受信任代理提供的地址”的官方实现。
- `peer_addr`（被控端）来自 `PeerMap` 中 `RegisterPeer/RegisterPk` 时由 hbbs 记录的 UDP/TCP 来源地址，不接受客户端自报 IP。
- 二者都来自官方连接层验证过的地址，不解析任何请求体里的 IP 字段。

### 2.4 能否确保同一次会话双方使用同一个中继？

**能。** 路径 A 中 `get_relay_server` 每个会话仅调用一次，结果经 `PunchHole/FetchLocalAddr → B → PunchHoleSent/RelayResponse → PunchHoleResponse` 由官方协议原样传递给双方（见 §1.3）。补丁**不新增缓存、不新增会话表**，所以：

- 主被控参数顺序无关（选择函数本身对 (pa,pb) 对称）；
- 同一 NAT 公网 IP 下的多设备不相关（选择按单次请求单次计算）；
- 协商过程中节点状态变化只影响“之后的新会话”，同一次已计算完成的结果两端一致。

### 2.5 官方已有健康检测如何复用？

`check_relay_servers()` 每 3s 对 `relay_servers0` 做 TCP 探测并写回可达子集 `relay_servers`。它在官方降级场景中持续生效（外挂不可用时官方就在健康子集里轮询）。本外挂的调度健康检测需要更细粒度（DNS、建连耗时、连续失败/恢复阈值、降级态、探测并发控制），官方机制不提供这些指标，故由 Go 检测模块补充；两者互不干扰。

### 2.6 外挂故障后如何实现官方原生降级？

Hook 中 `official_relay` 永远先于外挂调用算出；外挂超时（≤30ms，硬上限 50ms）、连接失败、HTTP 非 200、非法 JSON、`status=fallback`、返回地址不在可信列表（`relay_servers0` 或 `local_ip`）——全部直接返回 `official_relay`。同时：

- hbbs 不依赖外挂进程存活（`docker-compose.yml` 无 `depends_on`，连接失败即刻降级）；
- `RRM_HOOK_ENABLED=0` 或外挂被卸载后，hbbs 行为与官方完全一致；
- 熔断器（连续失败达阈值后冷却期内直接降级）避免每会话重复等待超时。

### 2.7 如何避免外挂请求阻塞官方事件循环？

- 两个调用点均位于 `handle_listener` `tokio::spawn` 的**每连接任务**内（`handle_listener_inner` → `handle_tcp` → `handle_punch_hole_request`），不在 `io_loop` 主 select 循环中；`await` 只挂起该连接对应的小任务。
- 唯一在 `io_loop` 内的路径（UDP PunchHoleRequest）在 1.1.16 已被官方禁用（`:427-430`），且 `handle_udp_punch_hole_request` 无调用点，补丁未触碰它。
- Hook 使用 `reqwest` 异步客户端（连接池复用、`no_proxy()`），`tokio::time::timeout` 包裹整个调用，`Semaphore::try_acquire` 有界并发（默认 64，满了立即降级不排队），响应体按 2048 字节硬上限读取。
- 没有同步阻塞调用、没有无限重试、没有无界队列/缓存。

### 2.8 官方版本变化后哪些接口最易发生兼容性问题？

按风险从高到低：

1. `handle_punch_hole_request` 中 `let mut relay_server = self.get_relay_server(...)` 语句形态或字段名变化（重命名 `addr`/`peer_addr`/`relay_server`）；
2. `relay_servers0` / `inner.local_ip` 字段改名或类型变化（Hook 签名参数来源）；
3. `handle_tcp` 中 `RelayResponse` 分支 `local_ip` 条件变化；
4. `lib.rs` 模块声明位置变化；
5. `get_relay_server` 签名变化；
6. 官方新增第三个 `get_relay_server` 真实调用点（需补 Hook 入口）。

`overlay/inject.py` 对以上全部采用**锚点+结构定位**并在失败时明确报错回滚；`overlay/verify.py` 的逐行 diff 审计与 `compatibility.json` 的 pristine 哈希会在版本漂移时第一时间失败，阻止不兼容补丁进入构建（详见 `docs/compatibility.md`）。

---

## 3. 分析结论

- 官方 hbbs 1.1.16 的中继选择集中在同步函数 `get_relay_server`，真实调用点仅 2 处（外加 1 处诊断命令），且都位于每连接异步任务内——具备做**异步最小外挂**的理想切点。
- 会话一致性、双方地址可信性、P2P 优先、认证/密钥/数据库均无需也不应改动，由官方协议与官方代码原样保证。
- 外挂只做三件事：把 (pa, pb) 发给本地 Go 服务、校验应答属于官方可信列表、异常时返回官方原值。
- 该方案已通过真实编译（debug + release）、11 个 Rust 单元测试与 10 个协议级端到端场景验证（见 `docs/test-report.md`）。
