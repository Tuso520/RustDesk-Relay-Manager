# 第三方组件与许可声明

本项目整体以 **GNU Affero General Public License v3.0（AGPL-3.0）** 发布，见 `LICENSE`。
因为 `rrm-hbbs` 镜像包含对 RustDesk Server OSS（AGPL-3.0）的修改版本，对外分发该镜像/二进制时，必须同时提供：
对应官方源码版本、本仓库的 Overlay 补丁（`overlay/`）、完整构建脚本（`scripts/build.sh`、`deploy/Dockerfile.hbbs`）以及本许可声明。

## 上游与运行时依赖

| 组件 | 版本 | 许可 | 用途 | 是否修改 |
|---|---|---|---|---|
| rustdesk-server（hbbs） | 1.1.16（commit `73523b31…`） | AGPL-3.0 | 官方 ID/会合服务器；Overlay 仅 2 处调用点 + 1 个新文件 | 是（最小 Overlay，见 `overlay/patches/1.1.16.patch`） |
| hbb_common（子模块） | `83419b6549636ee39dacef7776c473f5802e08d6` | AGPL-3.0 | 官方协议/工具库 | 否 |
| rustdesk-server 官方镜像（hbbr 地区中继） | `rustdesk/rustdesk-server:1.1.16` | AGPL-3.0 | 各地区仅运行官方 hbbr | 否 |
| rustdesk 客户端 | 1.5.5（仅分析） | AGPL-3.0 | 协商行为分析基线，不分发、不修改 | 否 |

## Go 外挂依赖（`manager/go.mod`）

| 模块 | 版本 | 许可 | 用途 |
|---|---|---|---|
| gopkg.in/yaml.v3 | v3.0.1 | MIT / Apache-2.0（双许可） | YAML 配置解析 |
| github.com/oschwald/maxminddb-golang | v1.13.1 | ISC | MMDB 读取 |
| golang.org/x/crypto | v0.31.0 | BSD-3-Clause | bcrypt 密码哈希 |
| golang.org/x/sys（间接） | v0.38.0 | BSD-3-Clause | 系统调用 |
| github.com/maxmind/mmdbwriter（仅测试） | v1.2.0 | Apache-2.0 | 生成合成 MMDB 测试夹具 |
| github.com/oschwald/maxminddb-golang/v2（仅测试间接） | v2.1.1 | ISC | mmdbwriter 依赖 |
| go4.org/netipx（仅测试间接） | 2023-11-29 | BSD-3-Clause | mmdbwriter 依赖 |

Go 标准库随 Go 工具链（BSD-3-Clause）。

## Rust 依赖（仅复用官方 hbbs 已有依赖，未新增 crate）

`overlay/relay_hook.rs` 只使用官方 `Cargo.lock` 中已存在的依赖：`reqwest`（MIT/Apache-2.0，rustdesk-org fork）、`serde_json`（MIT/Apache-2.0）、`tokio`（MIT）、`log`（MIT/Apache-2.0）、`std`。未修改 `Cargo.toml` / `Cargo.lock`。

## 容器基础镜像

| 镜像 | 用途 | 许可说明 |
|---|---|---|
| `golang:1.24-alpine` | 构建 manager | Go (BSD-3-Clause) + Alpine 组件 |
| `alpine:3.20` | manager 运行时 | MIT 等（见镜像内声明） |
| `rust:1.90-bookworm` | 构建 hbbs（与上游 CI 工具链一致） | MIT/Apache-2.0 + Debian 组件 |
| `debian:bookworm-slim` | hbbs 运行时 | Debian 自由软件许可 |
| `rustdesk/rustdesk-server:1.1.16` | 各地区 hbbr | AGPL-3.0（官方镜像） |

## GeoIP 数据

GeoLite2 数据库由 MaxMind 发布，受其最终用户许可协议（EULA）约束；本项目**不包含、不再分发**该数据库，也不在仓库中保存任何下载凭据。可通过环境变量 `RRM_GEOIP_LICENSE_KEY` 或自备兼容 MMDB（如 DB-IP Lite，CC BY 4.0）使用。

**DB-IP Lite 署名义务（CC BY 4.0）**：若启用 DB-IP 数据源，部署者须在面向用户的材料中保留署名：
"IP geolocation data by DB-IP.com (https://db-ip.com), licensed under CC BY 4.0"。
本项目在本文档与 `docs/deployment-guide.md` §4.4 中保留该署名；二次分发者同样须保留。

## Python 工具

`overlay/*.py`、`scripts/check-update.py` 仅使用 Python 标准库。
