# ThoughtFlow 实现状态与迭代 Backlog

> **事实基准日期**：2026-11-25（代码基线：`930e607`，即 `feat(workspace): unify content library and responsive interactions`）。
> 本文是 ThoughtFlow 当前实现现状、差距评估、验证基线与后续迭代规划的**唯一权威状态文档**，与 [产品需求文档（PRD）](thoughtflow-prd.md) 配套维护。

---

## 1. 系统架构与模块总览

ThoughtFlow 采用 Go 1.24 单入口二进制（`cmd/thoughtflow`）+ `magicCommon/framework` 生命周期与 EventHub/BackgroundRoutine + `magicEngine/http` + 必选 CGO 静态链接 DuckDB + 嵌入式原生 HTML/CSS/JS Web UI：

| 层级 | 模块 / 核心包 | 当前职责 |
|---|---|---|
| **应用与入口** | `cmd/thoughtflow`、`internal/modules/application/thoughtflow` | 进程锁与启动恢复、HTTP API 与 SSE 事件流、嵌入式静态资源服务、Outbox 重放与任务接续 |
| **业务运行单元** | `capture`、`refiner`、`expander`、`search`、`topic`、`compose`、`git_sync` | 多轮会话与归档、网页抓取与摘要/向量、4 路并行扩展、DuckDB 检索、专题工作区、冻结来源成文、本地白名单 Git 自动提交 |
| **类型化与成果集底座** | `documentprofile`、`documentstore`、`documentvalidation`、`documentflow`、`documentset`、`documentsetstore`、`documentsetflow` | Profile 模板与热加载、不可变版本链与 CAS、AST 结构/语义审查、多文件成果集规划/联合审查/SetHead 发布、公开交付校验与 Workorch 有界交接 |
| **工作区与内容库底座** | `workspace`、`appconfig`、`markdown`、`scratchpad`、`objectlocation`、`topicstore`、`contentlibrary`、`contentreference`、`composedraft`、`searchdb`、`thoughtlock`、`jobstore`、`ai`、`webfetch` | 目录与配置隔离、原子 Markdown（`sections-v3`）、位置登记与迁移恢复、统一内容库聚合与来源冻结、Responses/Embeddings 客户端与本地降级 |
| **嵌入式前端** | `web/`（`index.html`、`app.js`、`content-library.js`、`session-lock.js`、`i18n/`、`styles.css`） | v2 统一四入口工作台（总览/对话/笔记/专题）、顶部全局搜索、设置与帮助页面、双语字典（zh-CN/en-US）与组件/E2E/浏览器测试 |

---

## 2. 八大业务域实现现状与差距矩阵

| 业务域 | 状态 | 已落地实现 | 与目标 PRD 差距 / 已知痛点 |
|---|---|---|---|
| **1. 对话采集 & 自动归档** | 🟢 已闭环 | 多轮会话与重启恢复、URL/文本输入、单篇与成果集 `reopen-session`、自动匹配 Profile 并异步生成单篇/成果集草稿、任务取消/有限重试/投影恢复、`/v1/responses` + JSON 契约；已接入稳定网关 `Session-Id`、`prompt_cache_key`、共享上下文前置重排与 `cached_input_tokens` 观测 | 已完成 `P0-1`（缓存会话与观测）与 `P0-5`（从成果集直接发起新一轮对话修订）；后续按需针对真实网关压测缓存命中率 |
| **2. 原子笔记 & 无损导入** | 🟢 已闭环 | `sections-v3` 原子读写、多文件 `.md/.markdown` 无损导入（逐字节保留原件与下载摘要校验）、全文/源码/元数据完整阅读、编辑 CAS、可恢复删除 | 明确边界：仅导入 Markdown 文本，不连带本地图片/附件（UI 已显式提示） |
| **3. 后台加工 & 扩展** | 🟢 触发治理已收口 | `refiner` 网页抓取（本地 + `[reader]` 回退）、摘要/标签、仅元数据 Embedding；`expander` 支持 `[expander].enabled`、默认跳过无损导入文档（`skip_imported`）与成果集受管成员（`skip_managed_set_members`） | 已完成 `P0-4` 触发治理；普通手动/API 笔记仍默认保留 4 路并行扩展 |
| **4. 单篇类型化文档** | 🟢 已闭环 | 内置 design/research/article v2 与自定义 Profile 热加载、不可变修订链与 `If-Match` CAS、Goldmark AST 检查 + 独立语义/人工审查、受限局部修复、定稿与固定导出；详情页与检查对话框已对齐 4 态生命周期横幅与草稿/审查/定稿三阶段交互 | 已完成 `P1-5`（与成果集对齐状态心智与交付等级选择） |
| **5. 多文档成果集 & 工程交付** | 🟡 生产端闭环，外部未真验 | 6 篇工程/3 篇研究整套生成、共享事实/合同/义务/关系闭环、联合审查与风险台账、SetHead 原子发布、离线公开包（`scripts/designcheck`）、Workorch 有界交接预览/导出、缓存会话遥测与专题列表解耦 | ① 已完成 `P0-2`（受管成果集宿主默认不再混入用户专题列表）；<br>② 真实外部模型质量评估（AC-29）未运行；<br>③ Workorch 真实消费端联调（AC-30 / HC-01~08）未运行 |
| **6. 专题工作区** | 🟡 目录与引用闭环，旧模式已冻结 | `collection` 分组目录、计划项、4 阶段物理迁移与恢复、受控附件（32 MiB）、快照引用、交付包/完整备份与空工作区导入、成果集 `content-links` 挂载；默认 `/api/topics` 过滤受管成果集宿主；新建入口统一收敛为 `collection`，`[topic].aggregate_auto_match` 默认 `false` 冻结后台自动聚合 | 已完成 `P0-2` 与 `P1-4`（保留历史 `aggregate` 专题只读兼容与显式迁移转换） |
| **7. 内容库、检索与成文** | 🟢 已闭环 | DuckDB FTS + 向量检索、遵循全局/专题检索策略过滤、统一内容库聚合/平铺与准确计数、服务端冻结来源快照（`frozen_thought` / `document_set_member`）与成文保存；`#/search` 开放 `keyword` / `hybrid` / `semantic` 检索模式切换并在无向量索引时自动降级回关键词检索并提示 | 已完成 `P1-3`（Web 可选语义/混合检索开关与无索引平滑降级） |
| **8. Web v2、配置与 Git** | 🟡 本地 CI 全绿，远端 CI 待推 | v2 四主入口 + 全局搜索 + 设置/帮助页面、双语 i18n、本地白名单 Git 自动提交与 SSE 实时流；已修复启动渲染竞态与来源选择器焦点陷阱 | ① 本机 `make ci-check` 全 8 阶段已通过（含 Chrome 浏览器测试）；<br>② 尚缺推送后的远端 GitHub Actions CI 确认；<br>③ 仅支持本地 Git 提交（无 remote sync） |

---

## 3. 验证与验收基线矩阵

本节严格区分**已实测通过的确定性验证**与**尚未完成的真实环境/跨端验收**，不将 mock 回归或历史通过记录外推为当前全量通过：

| 验证维度 | 当前真实状态 | 证据与边界说明 |
|---|---|---|
| **Go 后端全量单测 / HTTP 回归** | ✅ 在最近代码基线通过 | 覆盖存储、位置迁移/恢复、AST 检查、成果集契约/公开包/交接、内容库与冻结来源回归；使用确定性本地模型夹具，不代表真实付费模型效果 |
| **Node 组件与 i18n 校验** | ✅ 在最近代码基线通过 | `node-check`、`node-test`（176/176）、`i18n-check`（7/7）在本轮收口后全量通过 |
| **API / SSE 端到端测试** | ✅ 在最近代码基线通过 | `make e2e-test`（41/41）基于真实二进制、临时磁盘工作区与本地测试模型网关通过 |
| **配置模板加载测试** | ✅ 本轮更新后已重跑通过 | `go test -v ./internal/pkg/appconfig/...` 验证刷新后的 `doc/application.example.toml` 可被配置加载器与默认断言全部通过 |
| **Web v2 浏览器自动化 & 本地 CI** | ✅ 本机 `make ci-check` 全绿 | `GOMAXPROCS=2 GOFLAGS=-p=2 make ci-check` 全部 8 阶段通过（含 `browser-test` Chrome 桌面/移动/超宽屏回归，Firefox/Safari 因本机宿主环境依规 skip，以及 `e2e-test`） |
| **最新提交远端 CI（Linux / macOS）** | ⚠️ 未验证 | 尚待推送本轮收口提交并获取 GitHub Actions 全绿结果 |
| **真实外部 LLM 质量评估（AC-29）** | ⏸️ 未执行 | 未在授权预算内使用真实远程 LLM 执行 6 篇工程设计全流程质量与跨模型稳定性对比 |
| **Workorch 真实消费端联调（AC-30 / HC-01~08）** | ⏸️ 未执行 | 生产端已按固定合同生成材料与边界检查，真实 Workorch 消费端身份、模板下界与状态机联调尚未运行 |

---

## 4. 下一阶段迭代 Backlog

### 4.1 P0（高优先级，近期推进）

| 编号 | 事项 | 目标与验收标准 | 参考依据 |
|---|---|---|---|
| **P0-1** | **LLM Prompt 缓存复用与观测优化** | ✅ **已完成**：同一 Capture/成果集关联生成发送稳定 `Session-Id` 与 `prompt_cache_key`；成员与草稿生成将稳定冻结源 `SharedPrefix` 置于可变 Profile/参数之前；JSON 与 SSE 响应解析并持久化 `cached_input_tokens` / `cached_input_tokens_known` / `cache_state`（保持 `store=false`） | [LLM 缓存核对](ThoughtFlow-LLM-Cache-Review-2026-11-04.md)、`internal/pkg/ai`、`documentsetflow` |
| **P0-2** | **成果集与用户专题列表解耦** | ✅ **已完成**：自动创建宿主专题标记 `ManagedDocumentSet`（含历史 `set-*` / `Head` 识别），`GET /api/topics` 默认过滤受管成果集宿主（可用 `?include_managed_sets=1` 显式查看）；成果集仅展示在“笔记 / 统一内容库”与总览，用户按需通过 `content-links` 显式关联专题 | `topicstore`、`contentlibrary`、`service.go` |
| **P0-3** | **修复并补齐 v2 浏览器验收与远端 CI** | 🟡 **本地全绿，远端待推**：已修复启动列表竞态、来源选择器焦点陷阱及浏览器测试导航时序，本机 `make ci-check` 8 阶段全通过；推送后补充远端 CI 记录 | [实施记录 v2](interaction/ThoughtFlow-Workspace-Interaction-Implementation-v2.md) |
| **P0-4** | **Expander 治理（开关与作用域过滤）** | ✅ **已完成**：新增 `[expander].enabled`、`skip_imported` 与 `skip_managed_set_members` 配置及默认跳过策略，覆盖导入文档与受管成果集成员拦截单测 | `internal/modules/expander`、`appconfig` |
| **P0-5** | **从已有成果集发起新一轮对话修订** | ✅ **已完成**：新增 `POST /api/document-sets/:id/reopen-session` 与成果集详情页/阅读页“继续讨论修订”入口；加载选定版本上下文与冻结 Profile 种子创建新会话并绑定 `DocumentSetID`，支持非破坏性多轮补充后重新归档演化版本 | `document_sets.go`、`web/content-library.js`、`web/app.js` |
| **P0-6** | **配置模板与配置文档同步** | ✅ **已在本轮完成**：补齐 `doc/application.example.toml` 与 `doc/thoughtflow-usage-config.md` 中缺失的 `[documents]`、`[expander]`、`[reader]` 配置节，刷新 `/v1/responses` 与现行 API 清单并通过 `appconfig` 测试 | [application.example.toml](application.example.toml)、[使用及配置说明](thoughtflow-usage-config.md) |

### 4.2 P1（中期迭代）

1. **真实外部 LLM 质量回归评估（AC-29）**：在授权费用与数据范围内，针对 6 篇工程设计与 3 篇研究报告开展真实模型产出质量与 JSON 稳定性评测。
2. **Workorch 真实消费端联合联调（AC-30 / HC-01~08）**：与真实 Workorch 服务联调有界交接材料、模板下界、资源物化及消费端状态机。
3. **Web 搜索开放可选语义/混合检索**：✅ **已完成**：`#/search` 新增关键词/混合/语义检索模式切换（默认 `keyword` 保持链接简洁），`/api/search` 在无向量索引或失败时平滑降级回关键词检索并回传 `effective_mode` 提示。
4. **专题聚合模式冻结与收口**：✅ **已完成**：新建专题默认并收敛为 `collection`，`[topic].aggregate_auto_match` 默认 `false` 冻结后台自动聚合；保留历史 `aggregate` 专题只读兼容、提示横幅及显式转集合工具。
5. **单篇类型化文档与成果集体验对齐**：✅ **已完成**：统一单篇 Typed Document 详情/编辑对话与 DocumentSet 的 4 态生命周期横幅（保存状态 / 检查状态 / 交付审批）、三阶段操作分组与交付等级选择。

### 4.3 明确不做 / 保持现状边界

1. **远程 Git push/pull 与多端同步**：不实现，保持纯本地白名单自动提交。
2. **多用户认证与权限体系**：不实现，保持本地单写进程工作台定位。
3. **Markdown 导入连带本地图片/附件**：不实现，保持逐字节无损导入 `.md` 原文与显式提示边界。
4. **无鉴权公开链接 `/p/thoughts/:id` 公网安全加固**：保持默认关闭与非重点演进方向。

---

## 5. 历史阶段验收索引

早期 M1–M3 基线、全功能审计、类型化文档、专题工作区、多文档成果集及工程设计交付的详细逐项映射表与过程记录，已归档至 [doc/archive/](archive/)，完整索引见 [ThoughtFlow 文档中心](README.md)。
