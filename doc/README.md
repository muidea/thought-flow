# ThoughtFlow 文档中心

> **文档维护口径**：[产品需求文档（PRD）](thoughtflow-prd.md) 与 [实现状态与迭代 Backlog](thoughtflow-implementation-status.md) 是当前产品需求、功能范围、实现现状、验证基线与下一阶段迭代规划的**唯一权威事实源（Single Source of Truth）**。配置变更须同步 [使用及配置说明](thoughtflow-usage-config.md) 与 [配置文件模板](application.example.toml)。

---

## 一、现行权威主文档

| 文档 | 用途 | 适用对象 |
|---|---|---|
| [产品需求文档（PRD）](thoughtflow-prd.md) | 当前产品定位（双层一体）、核心对象模型、端到端用户旅程、8 大业务域功能需求、非功能与安全隐私边界、Explicit Non-Goals | 产品 / 研发 / 评审 |
| [实现状态与迭代 Backlog](thoughtflow-implementation-status.md) | 运行单元与核心包总览、8 大业务域实现现状与差距矩阵、真实测试/验收基线、P0/P1 迭代 Backlog 与不做边界 | 研发 / 测试 / 项目排期 |
| [使用及配置说明](thoughtflow-usage-config.md) | 本机环境要求、启动参数、工作区与运行态目录布局、配置优先级、LLM/Embedding/Reader 策略、主要 API 清单与 CI 验证命令 | 使用者 / 部署 / 开发 |
| [Docker 容器化部署指南](docker-deployment.md) | Docker 与 Docker Compose 部署、配置挂载、数据卷权限与备份、单实例锁、`git_sync` 与反代 SSE 配置 | 部署 / 运维 |
| [配置文件模板](application.example.toml) | `application.toml` 权威默认配置模板（由 `internal/pkg/appconfig` 单测直接校验） | 部署 / 运维 |
| [全功能统一交互设计 v2](interaction/ThoughtFlow-Workspace-Interaction-Design-v2.md) | 现行 Web UI 统一信息架构（总览 / 对话 / 笔记 / 专题 + 全局搜索 + 设置与帮助）、页面主任务与交互约束 | 前端 / 产品 |
| [全功能统一交互实施记录 v2](interaction/ThoughtFlow-Workspace-Interaction-Implementation-v2.md) | v2 统一交互的产品代码落点、新增内容库与冻结来源 API 变更、已知浏览器验收限制 | 前端 / 测试 |

---

## 二、专题技术与待办参考

| 文档 | 说明 |
|---|---|
| [LLM 缓存使用率核对（2026-11-04）](ThoughtFlow-LLM-Cache-Review-2026-11-04.md) | 针对 `/v1/responses` 多成员生成的客户端会话标识、Prompt 前缀排序与 cached tokens 观测缺口分析（对应 Backlog P0-1） |
| [功能设计文档（早期基线）](thoughtflow-functional-design.md) | 2026-06 阶段功能设计参考基线，保留详细架构原则；当前需求范围以 PRD 与实现状态为准 |
| [业务模型与功能定义（早期基线）](thoughtflow-domain-models.md) | 2026-06 阶段领域模型参考基线；2026-10~11 新增的类型化文档、成果集与专题工作区模型详见对应实施记录及源码 |
| [总览对齐复核记录 v2](interaction/ThoughtFlow-Overview-Alignment-Review-v2.md) | v2 总览对齐复核差异矩阵与验证记录 |
| [笔记与成果集交互设计 v1](interaction/ThoughtFlow-Notes-DocumentSet-Interaction-v1.md) / [实施记录 v1](interaction/ThoughtFlow-Notes-DocumentSet-Implementation-v1.md) | v1 统一笔记列表与固定成果阅读设计/实施基线 |
| [交互原型 HTML（v2 / v1）](interaction/ThoughtFlow-Workspace-Interaction-Prototype-v2.html) | 静态演示原型（[v1 原型](interaction/ThoughtFlow-Notes-DocumentSet-Prototype-v1.html)）及配套截图与验证日志（`interaction/screenshots/`、`interaction/validation/`） |
| [复现补丁目录](repros/capture-archive-audit-2026-10-23.patch) | 历史问题最小复现补丁留档 |

---

## 三、历史阶段设计与验收归档（`doc/archive/`）

以下文档按演进阶段物理归档，保留当时的方案讨论、逐项验收映射与复核证据；不再作为当前产品需求或配置口径的直接依据。

### 1. 工程设计生成、公开交付与 Workorch 交接
- [ThoughtFlow 设计生成与交付代码收口方案 v1.0](archive/ThoughtFlow_设计生成与交付代码收口方案_v1.0.md)
- [工程设计生成与交付实施记录 v1](archive/ThoughtFlow-Engineering-Design-Closure-Implementation-v1.md)

### 2. 多文档成果集（DocumentSet）
- [Capture 文档成果集收口方案 v1](archive/ThoughtFlow-Capture-DocumentSet-Closure-Plan-v1.md)
- [Capture 文档成果集实现与验收记录 v1](archive/ThoughtFlow-Capture-DocumentSet-Implementation-v1.md)

### 3. 专题工作区（Topic Workspace）
- [专题工作区收口设计 v1](archive/ThoughtFlow-Topic-Workspace-Closure-Design-v1.md)
- [专题工作区首版实施与验收记录 v1](archive/ThoughtFlow-Topic-Workspace-Closure-Implementation-v1.md)
- [专题工作区复核修复记录（2026-10-23）](archive/ThoughtFlow-Topic-Workspace-Review-Repairs-2026-10-23.md)
- [专题工作区 R11/R16 恢复修复记录](archive/ThoughtFlow-Topic-Workspace-Recovery-Repairs-16deb90.md)

### 4. 单篇类型化文档（Typed Documents）
- [类型化文档收口方案 v1](archive/ThoughtFlow-Typed-Documents-Closure-Plan-v1.md)
- [类型化文档实现与验收记录](archive/Typed-Documents-Implementation.md)

### 5. 对话采集、自动归档与无损 Markdown 导入
- [Capture 文档 Profile 匹配与生成设计](archive/thoughtflow-capture-document-profile-design.md)
- [Capture 自动归档收口方案 v1](archive/ThoughtFlow-Capture-Archive-Closure-Plan-v1.md)
- [Capture 自动归档实施记录（2026-10-23）](archive/ThoughtFlow-Capture-Archive-Closure-Implementation-2026-10-23.md)
- [Capture 自动归档后续修复（2026-10-24）](archive/ThoughtFlow-Capture-Archive-Followup-2026-10-24.md)
- [Capture 回答契约收口记录（2026-10-23）](archive/ThoughtFlow-Capture-Answer-Closure-2026-10-23.md)
- [AetherRelay 客户端收口复核（2026-10-24）](archive/ThoughtFlow-AetherRelay-Client-Closure-Review-2026-10-24.md)
- [Markdown 导入与完整阅读（2026-10-26）](archive/ThoughtFlow-Markdown-Import-And-Reading-2026-10-26.md)
- [Compose 草稿与阅读器计划](archive/thoughtflow-compose-draft-reader-plan.md)

### 6. 元数据向量、全功能审计与早期 UX 收口
- [元数据向量策略（2026-10-23）](archive/ThoughtFlow-Metadata-Embedding-2026-10-23.md)
- [全功能审计报告（82b91d5，2026-10-22）](archive/ThoughtFlow-Full-Function-Audit-82b91d5-2026-10-22.md)
- [全功能审计修复记录（2026-10-22）](archive/ThoughtFlow-Full-Function-Audit-Closure-2026-10-22.md)
- [Web 交互与展示风格改造设计](archive/thoughtflow-web-ux-redesign.md)
- [Web UX 精简收口方案 v2](archive/thoughtflow-web-ux-polish-v2.md)
- [代码收口 Todo 清单](archive/thoughtflow-code-convergence-todo.md)
- [代码收口验证证据](archive/thoughtflow-code-convergence-todo-evidence.md)
