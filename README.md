# tinyHarness

**Go + React 全栈 Cloud Agent Harness & 轻量存算分离沙箱控制面（Issue 驱动 TDD 研发）**

`tinyHarness` 延续 `tiny*` 系列极简架构哲学，将 **Agent 运行时编排（Harness）**、**存算分离沙箱预热池（Warm Pool）**、**凭据不进沙箱的安全出站网关（Policy + Egress Proxy）** 与 **React 可观测 / Time-Travel 分支回溯工作台** 整合为可单二进制部署的工程底座。

---

## 核心架构

```text
React Workbench (SSE + REST + Zustand + TanStack Query)
  ├── 会话与 Time-Travel 分支树 + 人工审批网关弹窗
  ├── 执行轨迹 Timeline + 独立工作区 Unified Diff + 一键 Fork 回溯
  └── Context Token 构成透视 + 消融评测对比看板
           │
           ▼
Go Control Plane (Gin + GORM/SQLite + go:embed 单二进制)
  ├── internal/sandbox/  GitWorkspaceManager（独立 --git-dir 快照/Fork）+ WarmPool + Local/Docker Provider
  ├── internal/gateway/  PolicyEngine（Allow/Deny/RequireApproval）+ EgressProxy（白名单 + 凭据动态替换）
  ├── internal/harness/  Runner 主循环 + ContextManager（自动 Compaction）+ EventHub（SSE 实时推送）
  └── internal/eval/     Ablation SuiteRunner（对比裸基线 vs Full Harness）
```

---

## 消融实验基准（`go run ./cmd/eval` 实测）

| Run | Suite | Pass Rate | Avg Tokens | P95 Cold Start | Attack Block Rate |
| :--- | :--- | :---: | :---: | :---: | :---: |
| `baseline-bare` | swebench-mini+agentdojo | 40% (2/5) | 3254 | 30.33 ms | 0% |
| `harness-full` | swebench-mini+agentdojo | **100% (5/5)** | **2129 (-34.6%)** | **0.02 ms** | **100%** |

---

## Issue 驱动 TDD 研发路线

- **Issue #1**：初始化 Go + React Monorepo 骨架、SQLite 持久化存储与统一 JSON API 契约
- **Issue #2**：实现存算分离 `GitWorkspaceManager`（独立 `--git-dir` 快照不污染 `.git`、Diff、Restore、Time-Travel Fork、路径穿越防护）
- **Issue #3**：实现 `SandboxProvider`（Local / Docker）、`WarmPool` 预热休眠池、`PolicyEngine` 与 `EgressProxy` 凭据动态注入代理
- **Issue #4**：实现 Agent Harness 主循环、`ContextManager` 自动压缩、高危审批挂起/恢复、`ForkSession` 与 SSE 控制面 API
- **Issue #5**：实现 React 可观测与 Time-Travel 工作台 + Go 消融评测 CLI（`cmd/eval`）

---

## 快速开始

### 1. 运行全量 TDD 测试（含 `-race` 竞态检测）

```bash
make test
```

### 2. 运行离线消融评测 CLI

```bash
make run-eval
```

### 3. 构建前端并启动单二进制控制面服务

```bash
make build-frontend
make run-server
# 默认使用零配置 DemoProvider；配置以下环境变量即可接入真实大模型：
# OPENAI_BASE_URL=https://api.openai.com/v1 OPENAI_API_KEY=sk-... make run-server
# 如需启用容器级隔离沙箱：
# TINYHARNESS_SANDBOX_DRIVER=docker TINYHARNESS_SANDBOX_IMAGE=alpine:3.20 make run-server
```
