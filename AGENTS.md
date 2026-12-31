# AGENTS.md — tinyHarness 开发规范

本文件约束 `tinyHarness` 仓库的架构边界与 Issue 驱动 TDD 研发流程，保持项目极简、可验证、易维护。

## 1. 核心架构原则

- **Monorepo 结构**：`backend/`（Go + Gin + GORM + SQLite/Postgres）与 `frontend/`（React + Vite + TypeScript + Zustand + TanStack Query + Vitest）。
- **做减法**：不引入重型 DI 框架；通过接口解耦关键边界（`SandboxProvider`、`WorkspaceManager`、`ContextManager`、`PolicyEngine`、`LLMProvider`）；支持 `backend/web/embed.go` 单二进制部署。
- **Issue 驱动 TDD**：每个功能必须先关联 GitHub Issue，严格遵循 **Red（先写失败测试）→ Green（最小实现变绿）→ Refactor（整理并跑通全量 `-race` 测试）**。

## 2. 后端规范（Go）

- **统一响应**：所有 HTTP 接口返回 `{ "code": 0, "message": "ok", "data": ... }`；SSE 端点使用标准 `text/event-stream`。
- **存算分离**：计算沙箱实例无状态可随时休眠/销毁；工作区文件独立持久化，使用独立 `--git-dir` 管理快照，严禁污染业务仓库自身 `.git`。
- **安全边界**：真实凭据严禁注入沙箱环境变量，仅通过 Go Egress Proxy 在出站时做白名单动态替换。

## 3. 前端规范（React）

- **状态分层**：服务端数据用 `TanStack Query`；实时 SSE 轨迹、当前选中 Step/Branch 用 `Zustand`。
- **测试要求**：核心状态逻辑与工作台交互组件必须配套 Vitest 单测。
