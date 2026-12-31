# AI 辅助开发声明（AI-Assisted Development Notice）

本项目（RustDesk Relay Manager）是一个 **AI 辅助开发** 的开源项目。为透明起见，说明如下。

## 分工

| 环节 | 执行者 |
|---|---|
| 需求定义、架构决策、设计评审 | 人类（项目所有者 @[Tuso520](https://github.com/Tuso520)） |
| 代码生成（Go 外挂、Rust Hook、Overlay 工具、部署脚本、Web 管理页） | AI（多轮对话迭代） |
| 测试设计、自动化测试执行、结果核验 | AI 执行 + 人类复核 |
| 文档撰写 | AI 起草，随代码同步维护 |
| 生产部署决策与上线操作 | 人类 |

## 质量与真实性约束

- 所有声称的测试结果均来自自动化测试的实际输出（`build/reports/`、`tests/e2e/`），未实测项在 `docs/test-report.md` 中如实标注，**不编造进度与测试结果**。
- 对官方 rustdesk-server 的改动被约束在最小 Overlay（2 个调用点 + 1 个新文件），并通过 `overlay/verify.py` 的 16 项静态审计与协议级兼容 harness 持续验证。
- 安全关键路径（认证、会话、白名单、降级语义）经多轮人工与自动化交叉审查。

## 许可

本项目整体以 **AGPL-3.0** 发布（见 `LICENSE`）。AI 辅助生成的内容不改变许可条款；使用本项目时请同时遵守上游 [rustdesk-server](https://github.com/rustdesk/rustdesk-server)（AGPL-3.0）的许可要求。

## 引用 / 致谢

- 上游项目：[rustdesk/rustdesk-server](https://github.com/rustdesk/rustdesk-server)、[rustdesk/rustdesk](https://github.com/rustdesk/rustdesk)（客户端，仅作协议分析基线）
- 依赖清单见 `THIRD_PARTY_NOTICES.md`
