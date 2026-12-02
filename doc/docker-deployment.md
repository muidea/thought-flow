# ThoughtFlow Docker 容器化部署指南

本文档说明如何使用 Docker 与 Docker Compose 自托管部署 ThoughtFlow。容器镜像采用纯 `application.toml` 挂载配置，不引入环境变量覆盖业务配置。

## 1. 快速开始

### 使用预构建镜像（GHCR）

发布 `v*` tag 后，GitHub Actions 会自动构建并推送 `linux/amd64` 与 `linux/arm64` 多架构镜像到 `ghcr.io/muidea/thought-flow`（首次发布后请确认 GitHub Packages 中该镜像包为 Public 可见）：

```bash
docker compose up -d
```

升级到新版本：

```bash
docker compose pull && docker compose up -d
```

> 如果此前执行过 `docker compose up -d --build`，本地会残留同名的 `ghcr.io/muidea/thought-flow:latest` 构建镜像；后续切换到远端预构建镜像时同样执行 `docker compose pull && docker compose up -d` 即可。

### 本地构建并启动

在仓库根目录执行：

```bash
docker compose up -d --build
```

启动后查看状态与健康检查：

```bash
docker compose ps
docker compose logs -f thoughtflow
```

默认监听宿主机回环地址：

```text
http://127.0.0.1:8080/
```

## 2. 配置文件与 API Key

容器默认挂载 [deploy/docker/application.toml](../deploy/docker/application.toml) 到 `/config/application.toml:ro`，其关键默认值如下：

- `[server].host = "0.0.0.0"`、`port = 8080`
- `[workspace].content_dir = "/data/workspace"`
- `[runtime].state_dir = "/data/runtime"`

如需填写 `llm.api_key`、`embedding.api_key`、`reader.api_key` 或调整参数：

```bash
mkdir -p config
cp deploy/docker/application.toml config/application.toml
# 编辑 config/application.toml
```

然后在 `docker-compose.yml` 中将配置卷挂载改为：

```yaml
- ./config/application.toml:/config/application.toml:ro
```

> 仓库根目录 `.gitignore` 已忽略 `config/`，可避免把 API Key 提交进 Git。修改配置后执行 `docker compose restart thoughtflow` 生效。
>
> **权限提示**：容器默认以 `UID=10001` 运行；如果为 `config/application.toml` 设置了 `chmod 600` 但宿主机文件属主不是 `10001`，且未在 `docker-compose.yml` 中设置 `user: "${UID}:${GID}"`，容器将无法读取配置文件并会静默回退到内置默认值。建议执行 `chown 10001:10001 config/application.toml && chmod 600 config/application.toml`，或显式对齐 `user:`。

## 3. 目录结构、挂载权限与备份

容器内固定使用三个互不嵌套的目录，严格满足启动时的目录隔离校验：

| 容器内路径 | 挂载建议 | 说明 |
|---|---|---|
| `/config` | 只读挂载（`:ro`） | `application.toml` 及可选提示词文件 |
| `/data/workspace` | 读写持久卷 | Markdown 笔记、专题、不可变文档修订、`.scratchpad/`、`.git` |
| `/data/runtime` | 读写持久卷 | DuckDB 搜索索引、后台任务、日志、私有证据（`document-evidence/`、`compose-inputs/`） |

### Bind Mount 与宿主机文件属主

镜像默认以非 root 用户 `thoughtflow`（`UID=10001`、`GID=10001`）运行。如果希望直接在宿主机编辑 `/data/workspace` 中的 Markdown 文件，可将命名卷替换为宿主机目录，并显式对齐 UID/GID：

```yaml
services:
  thoughtflow:
    user: "${UID:-10001}:${GID:-10001}"
    volumes:
      - ./config/application.toml:/config/application.toml:ro
      - ./thoughtflow-workspace:/data/workspace
      - ./thoughtflow-runtime:/data/runtime
```

注意在启动前确保宿主机目录已创建且当前 `UID:GID` 具备读写权限。

### 备份范围

灾备或迁移时必须**同时备份 `/data/workspace` 与 `/data/runtime`**：`runtime` 中除了可重建的 DuckDB 搜索索引外，还包含 `document-evidence/`、`compose-inputs/`、后台任务与运行日志。建议先停止容器再拷贝或快照持久卷，保证 DuckDB 与工作区状态一致。

## 4. 单实例锁、优雅停机与健康检查

- **单实例强约束**：ThoughtFlow 启动时对工作区持有进程级 OS 写锁（`flock`），且 DuckDB 为单写者模型。**同一组数据卷只能运行一个容器实例**，切勿多副本挂载同一持久卷。
- **优雅停机**：进程收到 `SIGTERM` 后会在 `10s` 内执行优雅停机并释放写锁；`docker-compose.yml` 已将 `stop_grace_period` 设为 `15s`，避免被强杀。
- **内置健康检查**：镜像内置子命令 `thoughtflow healthcheck --config-dir /config`，读取配置中的服务端口并请求本机 `/health/ready`，无需在镜像中安装 `curl` 或 `wget`。也可在宿主机手动触发检查：

  ```bash
  docker compose exec thoughtflow /usr/local/bin/thoughtflow healthcheck --config-dir /config
  ```

## 5. Git 本地自动提交（`git_sync`）

镜像已预装 `git` 并配置系统级 `init.defaultBranch = main`、`safe.directory = /data/workspace` 以及默认 `user.name = ThoughtFlow`、`user.email = thoughtflow@localhost`，同时提供默认作者环境变量：

- `GIT_AUTHOR_NAME=ThoughtFlow`
- `GIT_AUTHOR_EMAIL=thoughtflow@localhost`
- `GIT_COMMITTER_NAME=ThoughtFlow`
- `GIT_COMMITTER_EMAIL=thoughtflow@localhost`

如需自定义提交者身份，可在 `docker-compose.yml` 的 `environment` 中取消注释并覆盖这些变量。

## 6. 反向代理与网络边界

ThoughtFlow 默认不提供多用户登录鉴权，`docker-compose.yml` 默认仅将端口绑定到 `127.0.0.1:8080:8080`。

如需从外部或局域网访问，请在宿主机前置反向代理（如 Nginx / Caddy / Traefik）并配置访问控制，同时注意 SSE 实时事件流（`/api/events`）需要关闭响应缓冲并拉长读超时。

Nginx 参考配置：

```nginx
client_max_body_size 50m;

location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
}

location /api/events {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_buffering off;
    proxy_cache off;
    proxy_read_timeout 3600s;
}
```

若启用公开分享链接（`public_thoughts_enabled = true`），请在挂载的 `application.toml` 中同步配置 `server.public_base_url` 为外部访问域名（例如 `"https://thoughtflow.example.com"`）。
