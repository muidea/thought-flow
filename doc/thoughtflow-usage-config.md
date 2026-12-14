# ThoughtFlow 使用及配置说明

本文说明 ThoughtFlow 的本地启动、工作区与运行态目录、配置优先级、LLM/Embedding/Reader 策略、主要 API、验证命令和当前验证限制。

## 1. 环境要求

本地开发和验证建议准备：

1. Go `1.24.x`。
2. Node.js `22.x`，用于嵌入式前端语法检查、组件测试、API/SSE E2E 和浏览器 smoke 测试。
3. Git，用于本地自动提交白名单 Markdown/YAML 变更。
4. Google Chrome 或 Chromium（以及可选 Playwright/Firefox），用于 `make browser-test`。
5. C/C++ 工具链及 CGO，用于 DuckDB 静态链接构建与测试。

所有构建均使用 DuckDB，没有 fallback store 或 `duckdb` build tag。使用 `make test` / `make check` 验证后端。

## 2. 启动服务

在仓库根目录执行：

```bash
make build
./thoughtflow
```

默认监听：

```text
http://127.0.0.1:8080/
```

也可以直接用 Go 启动：

```bash
go run ./cmd/thoughtflow
```

指定配置目录：

```bash
./thoughtflow --config-dir ./config
```

## 3. 工作区结构

`--config-dir` 只定位配置；以下相对路径均相对于启动时工作目录，不相对于配置目录。

默认内容工作区（`workspace.content_dir`）是：

```text
./thoughtflow-workspace
```

核心内容与受控侧文件结构：

```text
thoughts/              原子笔记与无损导入 Markdown（sections-v3）
topics/                专题目录（catalog、成员、快照、成果集 document-set/）
documents/             单篇类型化文档不可变修订链、报告与定稿记录（HEAD）
attachments/           工作区附件目录
document-formats/      自定义 DocumentFormat 草稿（drafts/）和已发布版本（published/）
.scratchpad/           采集会话草稿与上下文（不自动进入 Git）
.content-registry/     位置登记、私有恢复/合成来源快照（不进入 Git）
```

默认运行状态目录（`runtime.state_dir`）是：

```text
./thoughtflow-runtime
```

运行态目录结构：

```text
jobs/                  后台 Job 快照
logs/                  运行日志目录
*.duckdb               搜索索引数据库（可重建）
document-evidence/     类型化文档与来源摘录等私有证据（0600，灾备需与内容目录一并备份）
compose-inputs/        成文异步任务的冻结私有输入
```

持久知识事实源位于内容目录下的 Markdown/YAML 与不可变 `documents/` 修订链；`runtime.state_dir` 中 DuckDB 索引可重建，但私有证据、任务和日志在完整恢复/审计场景下需随内容目录一并备份。

## 4. 配置加载顺序

有效配置加载顺序为：

1. 内置默认值。
2. magicCommon 应用配置：`<config-dir>/application.toml`。
3. 启动参数 `--config-dir` 仅用于定位配置目录，不覆盖业务配置。

ThoughtFlow 复用 `magicCommon/framework/configuration`，默认配置目录来自操作系统用户配置目录（Linux 下通常是 `~/.config/thoughtflow`），可通过 `--config-dir` 覆盖。业务配置只读取 `application.toml` 和内置默认值，不读取环境变量覆盖。

启动时会校验配置目录与运行状态目录的隔离性：

1. `config-dir` 不能等于 `runtime.state_dir`。
2. `config-dir` 不能放在 `runtime.state_dir` 下。
3. `runtime.state_dir` 不能放在 `config-dir` 下。

推荐部署形态：

```text
/etc/thoughtflow/application.toml   配置文件
/var/lib/thoughtflow/runtime/       运行状态目录
```

## 5. 本地配置样例

完整带注释模板见 [doc/application.example.toml](application.example.toml)（示例部署路径：`~/.config/thoughtflow/application.toml`）：

```toml
[server]
host = "127.0.0.1"
port = 8080
public_thoughts_enabled = false
# public_base_url = "https://thoughtflow.example.com"

[workspace]
content_dir = "./thoughtflow-workspace"
auto_init_git = true

[runtime]
state_dir = "./thoughtflow-runtime"

[capture]
duplicate_policy = "warn"

[documents]
enabled = true
semantic_review = true
allow_manual = true
review_timeout_seconds = 45
concurrency = 2
max_repair_attempts = 2
families = "design,research,article"

[document_profiles]
enabled = true
custom_dir = ""
default_profile_id = "builtin.note"
auto_reload = true
reload_interval_seconds = 2
max_match_candidates = 10
max_format_bytes = 131072
max_sections = 32
max_repair_attempts = 2

[refiner]
concurrency = 2
url_fetch_timeout_seconds = 30

[expander]
enabled = true
skip_imported = true
skip_managed_set_members = true
pipeline_timeout_seconds = 0

[git_sync]
enabled = true
debounce_seconds = 5

[search]
duckdb_path = "thoughtflow.duckdb"
default_mode = "keyword"

[topic]
auto_weave = true
aggregate_auto_match = false
min_semantic_score = 0.78

[events]
sse_heartbeat_seconds = 20

[llm]
base_url = "https://api.openai.com"
api_key = ""
chat_model = "gpt-4o-mini"
timeout_seconds = 30

[llm.prompts]
capture_context_system_path = ""

[embedding]
base_url = "https://api.openai.com"
api_key = ""
model = "text-embedding-3-small"
timeout_seconds = 30

[reader]
enabled = true
base_url = "https://r.jina.ai/http://"
api_key = ""
timeout_seconds = 20
```

关键说明：

1. `search.duckdb_path` 为相对路径时，会解析到 `runtime.state_dir` 下。
2. 启动时显式设置服务名为 `thoughtflow`，模板无需配置 `endpointName`。
3. `llm.api_key` 为空时，摘要、扩展、成文、Profile 匹配和结构化文档生成走本地规则兜底；`embedding.api_key` 为空时使用本地确定性向量。
4. `document_profiles.custom_dir` 为空时使用 `<workspace>/document-formats`；只有 `published/<profile-id>/vN.md` 参与匹配和生成，且 `auto_reload = true` 时按周期热扫描，原地修改已发布版本会触发 hash 冲突并退出新匹配。
5. `[documents]` 独立控制类型化文档与成果集的审查、人工回退、超时与修复预算；`[expander]` 支持通过 `enabled`、`skip_imported` 与 `skip_managed_set_members` 控制自动扩展触发范围，`pipeline_timeout_seconds = 0` 时使用默认 30s 超时。

## 6. CLI 参数

仅支持配置目录定位参数：

| 参数 | 说明 |
|---|---|
| `--config-dir` | magicCommon 配置目录，读取其中的 `application.toml` |

## 7. Git Sync 配置

启用本地 Git 自动提交：

```toml
[git_sync]
enabled = true
debounce_seconds = 5
```

提交前需要工作区是 Git 仓库，并配置用户身份：

```bash
git -C thoughtflow-workspace init
git -C thoughtflow-workspace config user.name "ThoughtFlow"
git -C thoughtflow-workspace config user.email "thoughtflow@example.local"
```

`git-sync` 仅通过明确白名单提交业务资产（Thoughts、Topics、不可变文档与目录事实），严格排除 `.scratchpad/`、`.content-registry/`、`private`、运行态与 DuckDB 文件，且不执行 `git push/pull`。若 Git 仓库或身份不可用，系统状态、Job 和 `git.commit_failed` 事件会暴露可读错误。

## 8. LLM、Embedding 与 Reader 配置

### 8.1 LLM (`/v1/responses`)

ThoughtFlow 文本生成统一使用 OpenAI-compatible **`/v1/responses`** 接口：

```toml
[llm]
base_url = "https://api.openai.com"
api_key = "..."
chat_model = "gpt-4o-mini"
timeout_seconds = 30
```

协议与降级策略：

1. **归档/成果集严格模式**：归档规划、成员生成、联合审查与局部修复强制发送 `text.format: {"type":"json_object"}`，要求所选模型与网关支持，**不做纯文本降级**。
2. **普通结构化调用兼容探测**：非严格归档类的 JSON 抽取若收到明确且仅涉及格式参数的 `conversion_unsupported`，会在进程内对该 `(base_url, api_key, chat_model)` 身份记录降级状态（能力缓存上限 256 项，重启后重新探测），后续省略该参数，但返回仍须通过 JSON 解析与业务校验。
3. **关闭通用自动重试**：网络错误、HTTP 429/5xx、断线和读超时均不会自动原样重发；保留输入与诊断供显式重试。日志仅关联请求 ID、本地会话/任务、`failure_class`、`elapsed_ms` 等元信息，不记录凭据或提示词。
4. **单次超时与归档多步预算解耦**：`[llm].timeout_seconds` 控制单次 LLM 请求超时（远程长文或推理模型建议调至 `120`~`180` 秒）；单文档类型化归档的前置分类与最多 `max_repair_attempts` 轮确定性校验修复各自独立享有完整单次请求预算，总墙钟预算按 `(max_repair_attempts + 2) * timeout_seconds` 分配，不再共享单次倒计时。
5. **自定义会话 System Prompt**：可通过 `[llm.prompts].capture_context_system_path`（相对于 `<config-dir>`）覆盖内置提示词（`assets/prompts/capture_context_system.md`），但扩充文档类型应通过发布 `DocumentFormat` 实现。自定义 prompt 必须返回非空 `assistant_reply`。

### 8.2 Embedding (`/v1/embeddings`)

```toml
[embedding]
base_url = "https://api.openai.com"
api_key = "..."
model = "text-embedding-3-small"
timeout_seconds = 30
```

笔记向量仅使用标题、摘要与标签生成，不发送正文。

### 8.3 Reader 网页回退 (`[reader]`)

URL 抓取链路共享 `[reader]` 配置：本地 HTTP 抓取失败、非 2xx 或正文为空时才回退至 Reader。设置 `[reader].enabled = false` 可禁用所有外部 Reader 回退；启用时即使 `api_key` 为空也会向 `base_url` 发送目标 URL（设置页提供实际外发提示）。

## 9. 常用 API

所有 JSON API 响应统一包含结构化包络（导出/下载与 `/p/*` 公开正文路由除外）：

```json
{
  "request_id": "...",
  "data": {},
  "error": null
}
```

### 9.1 采集、笔记与无损导入
```text
POST /api/capture/sessions
GET  /api/capture/sessions/active
GET  /api/capture/sessions
GET  /api/capture/sessions/{id}
DELETE /api/capture/sessions/{id}
POST /api/capture/sessions/{id}/messages
POST /api/capture/sessions/{id}/context
POST /api/capture/sessions/{id}/intent
POST /api/capture/sessions/{id}/strategy
POST /api/capture/sessions/{id}/profile
PATCH /api/capture/sessions/{id}/parameters
GET/POST /api/capture/sessions/{id}/archive/preview
POST /api/capture/sessions/{id}/archive/draft
POST /api/capture/sessions/{id}/archive

GET/POST /api/thoughts
GET/PATCH/DELETE /api/thoughts/{id}
POST /api/thoughts/import
GET  /api/thoughts/{id}/markdown
GET  /api/thoughts/{id}/import-source
POST /api/thoughts/{id}/retry-refine
POST /api/thoughts/{id}/reopen-session
POST /api/thoughts/{id}/restore
GET  /api/thoughts/{id}/placement
PATCH /api/thoughts/{id}/search-policy
GET  /p/thoughts/{id}                  # 无鉴权只读端点，受 server.public_thoughts_enabled 控制
```

### 9.2 统一内容库、成文与检索
```text
GET  /api/content-library
POST /api/content-library/sources      # 冻结单篇或固定成果集成员作为来源快照
GET  /api/content-library/sources/{id}
GET  /api/content-library/sets/{id}
GET  /api/content-library/sets/{id}/markdown

GET/PUT/DELETE /api/compose/sources    # PUT/DELETE 须带 If-Match 版本前提
GET/POST /api/compose/drafts
GET/DELETE /api/compose/drafts/{draft_id}
POST /api/compose/drafts/{draft_id}/save

GET  /api/search                         # 支持 q、tags、topic_id、scope、mode=keyword|hybrid|semantic
POST /api/system/reindex
```

### 9.3 类型化文档、成果集与工程交接
```text
GET/POST /api/document-profiles
GET  /api/document-profiles/{id}?version=N
POST /api/document-profiles/validate
POST /api/document-profiles/publish
POST /api/document-profiles/reload

GET  /api/documents/{id}
POST /api/documents/{id}/revisions
POST /api/documents/{id}/validate
GET  /api/documents/{id}/validation-reports/{report_id}
POST /api/documents/{id}/repair
POST /api/documents/{id}/finalize
GET  /api/documents/{id}/revisions/{revision_id}/export
GET  /p/documents/{id}/revisions/{revision_id}
GET/POST /api/thoughts/{id}/document-conversions

GET/POST /api/document-set-profiles
POST /api/capture/sessions/{id}/document-set-plans
POST /api/capture/sessions/{id}/document-set-markdown-previews
POST /api/capture/sessions/{id}/document-set-runs
GET  /api/document-set-runs
GET  /api/document-set-runs/{id}
POST /api/document-set-runs/{id}/cancel|retry|recover
GET  /api/document-sets/{id}
GET  /api/document-sets/{id}/revisions/{revision}
GET  /api/document-sets/{id}/members/{key}/content
GET  /api/document-sets/{id}/search
POST /api/document-sets/{id}/reopen-session
POST /api/document-sets/{id}/reviews
POST /api/document-sets/{id}/finalizations
POST /api/document-sets/{id}/exports
POST /api/document-sets/{id}/handoff-previews
POST /api/document-sets/{id}/handoff-exports
POST /api/document-set-imports
```

### 9.4 专题工作区、作业与系统观测
```text
GET/POST /api/topics                     # GET 默认过滤受管成果集宿主，可用 ?include_managed_sets=1 查看全部
GET/PUT/DELETE /api/topics/{id}
GET/PUT /api/topics/{id}/catalog
POST /api/topics/{id}/entries
DELETE /api/topics/{id}/entries/{entry_id}
GET  /api/topics/{id}/entries/{entry_id}/content
POST /api/topics/{id}/entries/{entry_id}/drafts
PATCH /api/topics/{id}/settings
GET/PUT /api/topics/{id}/content-links
GET  /api/topics/{id}/content-library
POST /api/topics/{id}/resources
GET  /api/resources/{id}/content
POST /api/topics/{id}/snapshots
POST /api/topics/{id}/migrations/preview
POST /api/topics/{id}/migrations
POST /api/topics/{id}/mode-conversions/preview
POST /api/topics/{id}/mode-conversions
POST /api/topics/{id}/exports
GET  /api/topics/{id}/exports/{export_id}
GET/POST /api/topic-imports
GET  /api/topic-imports/{id}
GET  /api/topics/{id}/activity
GET  /api/workspace/operations
GET  /api/operations/{id}
POST /api/operations/{id}/retry

# 聚合专题次级/冻结路由：
POST /api/topics/{id}/refresh
GET  /api/topics/{id}/candidates
POST /api/topics/{id}/weave-preview
GET  /api/topics/{id}/weave-proposals
GET  /api/topics/{id}/weave-proposals/{proposal_id}
POST /api/topics/{id}/weave-accept

GET  /api/jobs
GET  /api/jobs/{id}
GET  /api/events
GET  /api/system/status
GET  /api/system/privacy
GET  /api/system/metrics
GET  /metrics
GET  /health/live
GET  /health/ready
```

### 9.5 并发控制与幂等约定
- `GET /api/compose/sources` 与 `GET /api/documents/{id}` 分别返回 `version` 与 `head.generation`；更新需携带 `If-Match`（缺少返回 `428`，版本冲突返回 `409`，不满足业务/交付规则返回 `422`）。
- 专题目录/设置/检查/定稿使用 `operation_id` 幂等重放，避免重试重复执行。

## 10. 验证与 CI

日常开发轻量验证：

```bash
make check
```

完整验证矩阵（含浏览器 smoke 与 API/SSE E2E）：

```bash
make ci-check
```

本机 DuckDB 链接若需额外指定 `libstdc++` 搜索路径：

```bash
make check CGO_LDFLAGS=-L/tmp
```

GitHub Actions 位于 `.github/workflows/ci.yml`，运行 `make ci-check`。

## 11. 当前验证限制

嵌入式 UI browser smoke 矩阵声明 Chrome、Firefox、Safari 三类目标；在 Linux 测试机上，Safari/WebKit 因缺少系统多媒体依赖无法运行而跳过。此外，v2 统一交互最近一次在本机执行 `make ci-check` 时因 Chromium DevTools 启动失败尚未闭环浏览器全量交互回归（详见 [实现状态与迭代 Backlog](thoughtflow-implementation-status.md)）。
