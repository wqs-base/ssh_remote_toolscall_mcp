# SSH Remote MCP

SSH Remote MCP 由两个 Go 可执行程序组成：本地 MCP Server `ssh-remote-mcp` 监听 `127.0.0.1:8899`，通过 SSH 在远程 Linux 主机部署并启动 `remote_tool` Agent，再通过 SSH Local Port Forwarding 把 MCP 工具调用转发到远程回环地址上的 Agent HTTP API。

面向 Agent 的启用、注册与操作步骤见 [docs/agent-mcp-guide.md](docs/agent-mcp-guide.md)。

## 功能范围

当前版本 `0.1.0` 实现以下能力：

- MCP Streamable HTTP（`/mcp`，无状态模式），注册 19 个稳定工具。
- 主机配置 CRUD、SSH 连接管理、单飞去重、Keepalive、断线检测和动态本地端口转发。
- 密码、私钥、SSH Agent 认证；Host Key 通过 `known_hosts` 或固定 SHA256 指纹严格校验。
- 远程架构识别、`remote_tool` 自动上传（SHA256 校验）、启动、停止、状态查询、升级与失败回滚。
- 13 个 Native Tools：`grep`、`find`、`read_file`、`write_file`、`edit_file`、`list_dir`、`file_stat`、`ps`、`kill`、`system_info`、`disk_usage`、`git_status`、`git_diff`。
- 同步 Shell、异步任务、stdout/stderr 分离、stdin 输入、PTY 交互、输出分段读取、超时、进程组取消、Agent 重启后的任务接管。
- 本地 SQLite 迁移与审计、连接历史保留策略；远程任务 SQLite 元数据与输出文件保留策略。
- 本地管理 REST API（与 MCP 共用 `127.0.0.1:8899`）。
- `credential` 凭据管理子命令：`set`、`import`、`remove`、`list`，添加凭据前执行 SSH 连通性验证。

MVP 之外未实现的内容：WebSocket `/events` 事件流、systemd 用户服务、动态 MCP Tool 注册、Web 管理前端、多用户权限体系。

## 系统组成与数据流

```text
MCP Client
    |  POST /mcp (Streamable HTTP)
    v
ssh-remote-mcp :8899
    |-- MCP Tools / Host Manager / SSH Manager / SFTP / Tunnel Manager / Remote HTTP Client
    |-- SQLite ~/.ssh-remote-mcp/data.db
    |
    |  HTTP over SSH Local Port Forward (127.0.0.1:<dynamic> -> remote 127.0.0.1:18765)
    v
remote_tool (remote Linux, listens on 127.0.0.1:18765)
    |-- Bearer Token 中间件
    |-- Tool Registry + Native Tools + Shell Executor + Task Manager
    |-- SQLite ~/.remote_tool/data/remote_tool.db
    |-- 输出文件 ~/.remote_tool/data/tasks/{task_id}/stdout.log*
```

远程 Agent 目录结构：

```text
~/.remote_tool/
    bin/remote_tool
    bin/remote_tool.prev          # 升级回滚备份
    config/config.yaml
    config/token                  # 0600，每主机独立 Token
    data/remote_tool.db
    data/tasks/{task_id}/stdout.log
    data/tasks/{task_id}/stderr.log
    logs/agent.log
    runtime/agent.pid
    runtime/agent.lock            # flock 单实例锁
```

## 使用流程示意

```mermaid
flowchart TD
    subgraph P1["1. 本地准备"]
        A["构建或解压发布目录<br/>ssh-remote-mcp + dist/remote_tool-linux-*"] --> B["启动本地 MCP Server<br/>127.0.0.1:8899"]
        B --> C["在 MCP 客户端注册<br/>http://127.0.0.1:8899/mcp"]
        C --> D["（可选）本地终端预置凭据<br/>ssh-remote-mcp credential set mypc --host H --username U"]
    end

    subgraph P2["2. 添加并连接主机"]
        E["ssh_add_host<br/>auth_type=password，auth_ref=credential:mypc"] --> F["ssh_connect"]
        F --> G{"SSH 连接与 Host Key 校验"}
        G -->|失败| H["ssh_status 查看 last_error<br/>修正凭据、指纹或 known_hosts"]
        H --> F
        G -->|成功| I["探测 uname -s 与 uname -m<br/>按需 SFTP 上传 remote_tool 并校验 SHA256"]
        I --> J["写入配置与 Token<br/>后台启动 remote_tool"]
        J --> K["建立 SSH 隧道<br/>127.0.0.1:动态端口 → 远程 127.0.0.1:18765"]
        K --> L{"/health 与协议版本校验"}
        L -->|失败| H
        L -->|成功| M["READY<br/>SSH、Agent、隧道、健康检查全部通过"]
    end

    subgraph P3["3. 执行远程操作"]
        M --> N1["Native Tools<br/>remote_grep、remote_find、remote_read_file<br/>remote_write_file、remote_execute、remote_system_info"]
        M --> N2["同步 Shell<br/>remote_shell 返回 exit_code、stdout、stderr"]
        M --> N3["异步任务<br/>remote_shell_start 返回 task_id"]
        N3 --> O1["remote_task_status 轮询状态"]
        N3 --> O2["remote_task_output 按 offset 读取 stdout / stderr"]
        N3 --> O3["remote_task_input 写入 stdin 或 PTY"]
        N3 --> O4["remote_task_cancel 取消整个进程组"]
    end

    subgraph P4["4. 断开与恢复"]
        M -.->|"SSH 断开或本地服务退出"| Q["远程任务继续运行"]
        Q -.->|"重新 ssh_connect"| M
        M --> R["ssh_disconnect 或 ssh_remove_host"]
    end

    D -.-> E
```

操作步骤：

1. 构建或解压发布目录，启动 `ssh-remote-mcp`，在 MCP 客户端注册 `http://127.0.0.1:8899/mcp`。
2. 需要避免密码进入对话时，在本地终端执行 `ssh-remote-mcp credential set <id> --host <host> --username <user>` 预置凭据。
3. 调用 `ssh_add_host` 添加主机；调用 `ssh_connect` 完成 SSH 连接、Agent 部署、隧道建立和健康检查，直到 `ready=true`。
4. 按任务类型选择工具：结构化操作使用 Native Tools，短命令使用 `remote_shell`，长时间任务使用 `remote_shell_start` 并通过 `remote_task_*` 轮询、读取输出、输入或取消。
5. SSH 断开后重新调用 `ssh_connect`，使用原 `task_id` 和 `offset` 继续读取任务；结束时调用 `ssh_disconnect` 或 `ssh_remove_host`。

## 构建与发布

要求 Go 1.26 及以上版本。构建产物位于 `dist/`：

```bash
./scripts/build.sh
# 本地 MCP Server
# dist/ssh-remote-mcp                  # 当前 Linux 主机架构副本
# dist/ssh-remote-mcp-linux-amd64
# dist/ssh-remote-mcp-linux-arm64
# dist/ssh-remote-mcp-windows-amd64.exe
# dist/ssh-remote-mcp-windows-arm64.exe
# 远程 Agent（远程主机为 Linux）
# dist/remote_tool-linux-amd64
# dist/remote_tool-linux-arm64
# dist/remote_tool (当前主机架构的副本)

./scripts/package.sh
# 分发文件夹（可直接复制或压缩分发）
# release/ssh-remote-mcp-0.1.0-linux-amd64/
# release/ssh-remote-mcp-0.1.0-linux-arm64/
# release/ssh-remote-mcp-0.1.0-windows-amd64/
# release/ssh-remote-mcp-0.1.0-windows-arm64/
# 压缩包
# dist/ssh-remote-mcp-0.1.0-linux-amd64.tar.gz
# dist/ssh-remote-mcp-0.1.0-linux-arm64.tar.gz
# dist/ssh-remote-mcp-0.1.0-windows-amd64.zip
# dist/ssh-remote-mcp-0.1.0-windows-arm64.zip
```

每个分发文件夹包含该平台的本地 MCP Server、两个 Linux 架构的远程 Agent 二进制、配置示例和说明文件：

```text
release/ssh-remote-mcp-0.1.0-windows-amd64/
├── ssh-remote-mcp.exe
├── dist/
│   ├── remote_tool-linux-amd64
│   └── remote_tool-linux-arm64
├── configs/
│   ├── config.example.yaml
│   └── agent.config.example.yaml
├── docs/
│   └── agent-mcp-guide.md
└── README.md
```

Linux 文件夹中的本地可执行文件名为 `ssh-remote-mcp`。`dist/` 压缩包由对应分发文件夹直接生成，内容一致。分发文件夹输出目录可通过环境变量 `RELEASE_DIR` 修改，版本号可通过 `VERSION` 修改；脚本每次执行前会清空 `release/` 后重新生成。

`ssh-remote-mcp` 按目标主机架构在 `agent.binaries_dir` 中查找 `remote_tool-linux-amd64` 或 `remote_tool-linux-arm64`。相对路径先按当前工作目录解析，再按可执行文件所在目录解析。Windows 版 MCP Server 仍只向远程 Linux 主机上传 Linux 版 `remote_tool`，`remote_tool` 不提供 Windows 版本。Windows 版已完成交叉编译和 zip 打包，尚未在 Windows 主机上实际运行验证；源码中 `remote_tool` 依赖 Linux 进程组接口，在 Windows 上只能构建 `./cmd/ssh-remote-mcp`，不能执行 `go build ./...`。

## 运行本地服务

```bash
cp configs/config.example.yaml ~/.ssh-remote-mcp/config.yaml
./dist/ssh-remote-mcp
# 或指定配置和数据目录
./dist/ssh-remote-mcp --config /path/to/config.yaml --data-dir /path/to/data --listen 127.0.0.1:8899 --log-level info
```

启动流程：读取配置与环境变量，创建数据目录、日志目录和运行时目录，初始化 SQLite 并执行迁移，启动 HTTP 服务，加载主机配置，对 `auto_connect=true` 的主机异步执行连接流程。收到 `SIGINT` 或 `SIGTERM` 后停止接受新请求，关闭隧道与 SSH 连接，停止后台协程并关闭数据库。退出不会停止远程 Agent 和正在运行的任务。

### Windows 本地运行

使用 `ssh-remote-mcp-0.1.0-windows-amd64.zip`（或 `windows-arm64`）解压后的目录，在 PowerShell 中执行：

```powershell
Expand-Archive .\ssh-remote-mcp-0.1.0-windows-amd64.zip -DestinationPath .\ssh-remote-mcp
cd .\ssh-remote-mcp
.\ssh-remote-mcp.exe --version
# ssh-remote-mcp 0.1.0 protocol=1 api=v1

# 前台启动
.\ssh-remote-mcp.exe

# 或后台启动
New-Item -ItemType Directory -Force "$env:USERPROFILE\.ssh-remote-mcp" | Out-Null
$p = Start-Process -FilePath .\ssh-remote-mcp.exe `
  -ArgumentList '--data-dir', "$env:USERPROFILE\.ssh-remote-mcp" `
  -WindowStyle Hidden -PassThru
$p.Id | Set-Content "$env:USERPROFILE\.ssh-remote-mcp\ssh-remote-mcp.pid"

# 健康检查（PowerShell 中 curl 是 Invoke-WebRequest 别名，使用 curl.exe 或 Invoke-RestMethod）
Invoke-RestMethod http://127.0.0.1:8899/api/v1/health
```

Windows 默认路径：

| 项目 | 路径 |
| --- | --- |
| 数据目录 | `%USERPROFILE%\.ssh-remote-mcp` |
| 配置文件 | `%USERPROFILE%\.ssh-remote-mcp\config.yaml` |
| 日志文件 | `%USERPROFILE%\.ssh-remote-mcp\logs\ssh-remote-mcp.log` |
| 凭据目录 | `%USERPROFILE%\.ssh-remote-mcp\credentials` |
| Token 目录 | `%USERPROFILE%\.ssh-remote-mcp\tokens` |
| known_hosts 默认值 | `%USERPROFILE%\.ssh\known_hosts` |

Windows 下的运行限制：

- 不要单独移动 `ssh-remote-mcp.exe`；保持 `ssh-remote-mcp.exe` 与 `dist\remote_tool-linux-amd64`、`dist\remote_tool-linux-arm64` 的相对位置，或在配置中用绝对路径设置 `agent.binaries_dir`。
- `auth_type=agent` 通过 `SSH_AUTH_SOCK` Unix Socket 连接 ssh-agent，Windows OpenSSH 默认使用命名管道，不能直接使用；Windows 本地使用 `password`、`password_env`、`private_key_path` 或 `auth_ref`。
- Windows 上 `os.Chmod` 只影响只读属性，凭据与 Token 文件的访问控制依赖 `%USERPROFILE%` 目录的 Windows ACL；`0600`/`0700` 权限语义仅在 Linux 上完整生效。
- 未签名的 `ssh-remote-mcp.exe` 首次运行可能触发 Windows SmartScreen 提示，需要选择允许运行。

MCP 端点：`http://127.0.0.1:8899/mcp`。客户端配置示例（不同客户端的字段名可能不同，URL 与传输类型一致）：

```json
{
  "mcpServers": {
    "ssh-remote-mcp": {
      "type": "http",
      "url": "http://127.0.0.1:8899/mcp"
    }
  }
}
```

直接使用 HTTP 调用 MCP 的示例：

```bash
curl -sS -X POST http://127.0.0.1:8899/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"curl","version":"1"}}}'
```

通过 MCP 添加并连接主机（密码只出现在请求中，不写入 SQLite 与日志）：

```json
{
  "jsonrpc": "2.0",
  "id": 2,
  "method": "tools/call",
  "params": {
    "name": "ssh_add_host",
    "arguments": {
      "host_config": {
        "name": "lab-1",
        "host": "192.0.2.10",
        "port": 22,
        "username": "ops",
        "auth_type": "password",
        "password": "<password>",
        "remote_agent_port": 18765,
        "auto_connect": false
      }
    }
  }
}
```

`ssh_connect` 返回 `ready=true` 时，SSH 连接、Agent 运行、隧道和健康检查同时成立。

## 配置说明

本地配置见 `configs/config.example.yaml`，默认路径 `~/.ssh-remote-mcp/config.yaml`，文件不存在时使用内置默认值。支持环境变量覆盖：

| 环境变量 | 作用 |
| --- | --- |
| `SSH_REMOTE_MCP_CONFIG` | 配置文件路径 |
| `SSH_REMOTE_MCP_LISTEN` | 本地监听地址 |
| `SSH_REMOTE_MCP_DATA_DIR` | 数据目录 |
| `SSH_REMOTE_MCP_LOG_LEVEL` | 日志级别 |
| `SSH_REMOTE_MCP_LOG_FORMAT` | `text` 或 `json` |
| `SSH_REMOTE_MCP_KNOWN_HOSTS` | known_hosts 路径 |
| `SSH_REMOTE_MCP_AGENT_BINARIES_DIR` | 远程 Agent 二进制目录 |

远程 Agent 配置见 `configs/agent.config.example.yaml`，由本地安装流程写入 `~/.remote_tool/config/config.yaml`。手动运行：

```bash
./dist/remote_tool --config ~/.remote_tool/config/config.yaml --listen 127.0.0.1:18765 --data-dir ~/.remote_tool
```

Agent 启动时要求 Token 文件存在且非空，取得 `runtime/agent.lock` 的排他 `flock` 后写入 `runtime/agent.pid`。同一数据目录已有实例运行时，新实例以非零状态退出。

## 凭据与 Host Key

SQLite 的 `hosts.auth_ref` 只保存凭据引用，不保存密码或私钥正文。支持的引用格式：

| `auth_ref` | 含义 |
| --- | --- |
| `credential:<id>` | 本地凭据文件 `<data_dir>/credentials/<id>`，权限 `0600`，目录权限 `0700` |
| `env:<NAME>` | 从环境变量读取密码，或读取私钥路径/PEM 内容（`auth_type=key`） |
| `file:<path>` | 从本地文件读取密码或私钥；`auth_type=key` 也接受绝对路径 |

`ssh_add_host` 的 `host_config` 接受 `password`、`password_env`、`private_key_path`、`auth_ref` 四选一，也可以使用 `auth_type=agent` 走 `SSH_AUTH_SOCK`。`password` 会写入上述 `0600` 凭据文件，`auth_ref` 记录为 `credential:<host_id>`。`private_key_path` 只保存路径引用 `file:<path>`，私钥不会上传到远程主机。带口令的私钥暂不支持，需改用 `auth_type=agent`。

### 凭据管理子命令

`ssh-remote-mcp credential` 子命令用于在本地终端管理 `credential:<id>` 凭据文件，密码不经过 MCP 工具参数。`set` 和 `import` 在写入前会使用该密码执行一次真实 SSH 握手（包含 TCP 连接、Host Key 严格校验和密码认证），验证失败时不写入文件、不覆盖已有凭据：

```bash
# 从终端无回显读取密码，验证连通性后写入 <data_dir>/credentials/<id>
ssh-remote-mcp credential set lab1 --host 192.0.2.10 --port 22 --username ops

# 脚本方式：从标准输入读取密码
printf '%s\n' "$SSH_PASSWORD" | ssh-remote-mcp credential set --stdin --host 192.0.2.10 --username ops lab1

# 从文件导入密码（去掉末尾换行）并验证连通性
ssh-remote-mcp credential import --host 192.0.2.10 --username ops lab1 /secure/password.txt

# 列出凭据 ID（不输出密码内容）
ssh-remote-mcp credential list

# 删除凭据文件
ssh-remote-mcp credential remove lab1
```

常用参数：

| 参数 | 说明 |
| --- | --- |
| `--host`、`--username` | 必填，用于连通性验证的目标主机与用户名 |
| `--port` | SSH 端口，默认 `22` |
| `--host-key-fingerprint` | 固定 `SHA256` Host Key 指纹；省略时使用 `known_hosts` 校验 |
| `--known-hosts` | 覆盖 `known_hosts` 路径 |
| `--config`、`--data-dir` | 指定配置文件或数据目录，决定凭据文件写入位置 |
| `--stdin` | 仅 `set` 使用，从标准输入读取密码 |

添加引用已有凭据的主机时，`host_config` 只包含引用，不包含密码：

```json
{
  "host_config": {
    "name": "lab-1",
    "host": "192.0.2.10",
    "port": 22,
    "username": "ops",
    "auth_type": "password",
    "auth_ref": "credential:lab1"
  }
}
```

`ssh_add_host` 与 `PUT /api/v1/hosts/{id}` 在添加或更新时会检查 `credential:<id>` 对应文件存在、不是目录且权限为 `0600`（Windows 上跳过权限位检查）。通过 `ssh_remove_host` 或 `DELETE /api/v1/hosts/{id}` 删除引用该凭据的主机时，对应凭据文件也会被删除。凭据验证失败时退出码为 `1`，错误信息不包含密码。

Host Key 校验规则：

- 配置了 `host_key_fingerprint`（`SHA256:<base64>` 或裸 base64）时，只接受指纹完全匹配的密钥。
- 未配置指纹时，必须通过 `ssh.known_hosts_path`（默认 `~/.ssh/known_hosts`）校验。未知主机或密钥不匹配都会拒绝连接，不存在无条件接受未知密钥的回调。
- 使用 `known_hosts` 时，客户端只提供该主机在 `known_hosts` 中已记录的密钥类型（RSA 同时提供 `rsa-sha2-512`、`rsa-sha2-256`、`ssh-rsa`），与 OpenSSH 行为一致。主机在 `known_hosts` 中没有任何记录时连接失败，并在错误中给出服务器密钥指纹。

Agent Token 每个主机独立生成（32 字节随机数的十六进制字符串），保存在 `<data_dir>/tokens/<host_id>`（`0600`）并写入远程 `~/.remote_tool/config/token`（`0600`）。本地 Token 缺失时会通过已认证的 SSH 会话读取远程 Token 并保存到本地。

## 本地管理 API

监听 `127.0.0.1:8899`，响应使用与 Agent 相同的统一信封 `{request_id, success, data, error, timestamp}`。管理 API 无独立鉴权，依赖回环地址限制；不要将监听地址暴露到非回环网络。

| Method | Path | 功能 |
| --- | --- | --- |
| `POST` | `/mcp` | MCP Streamable HTTP |
| `GET` | `/api/v1/health` | 本地服务健康检查 |
| `GET` | `/api/v1/hosts` | 主机列表与运行状态 |
| `POST` | `/api/v1/hosts` | 添加主机 |
| `GET` | `/api/v1/hosts/{id}` | 主机配置与状态 |
| `PUT` | `/api/v1/hosts/{id}` | 更新主机配置（已连接时拒绝） |
| `DELETE` | `/api/v1/hosts/{id}` | 断开并删除主机及本地凭据、Token |
| `POST` | `/api/v1/hosts/{id}/connect` | 连接、部署/启动 Agent、建立隧道并等待 READY |
| `POST` | `/api/v1/hosts/{id}/disconnect` | 关闭 SSH 连接与隧道 |
| `GET` | `/api/v1/hosts/{id}/status` | 运行状态 |
| `POST` | `/api/v1/hosts/{id}/agent/install` | 强制安装/升级并重启 Agent，失败时回滚 |
| `POST` | `/api/v1/hosts/{id}/agent/start` | 启动已安装的 Agent |
| `POST` | `/api/v1/hosts/{id}/agent/stop` | 停止 Agent |
| `GET` | `/api/v1/hosts/{id}/agent/status` | 查询 Agent 状态；未连接时返回最近一次持久化观测 |

主机状态字段：`ssh_status`（`disconnected`/`connecting`/`connected`/`error`）、`agent_status`（`unknown`/`not_installed`/`installed`/`starting`/`running`/`unhealthy`/`error`）、`tunnel_ready`、`health_check_passed`、`local_port`。`ready` 由 `ssh_connected && agent_running && tunnel_ready && health_check_passed` 实时推导，不读取数据库中的持久化状态。后台健康检查按 `agent.health_interval` 刷新状态。

## MCP 工具

| 工具 | 参数 | 功能 |
| --- | --- | --- |
| `ssh_add_host` | `host_config` | 添加主机 |
| `ssh_list_hosts` | 无 | 列出主机与状态 |
| `ssh_remove_host` | `host_id` | 删除主机配置及本地凭据/Token |
| `ssh_connect` | `host_id` | 连接并确保 READY |
| `ssh_disconnect` | `host_id` | 断开连接 |
| `ssh_status` | `host_id` | 查看状态 |
| `remote_execute` | `host_id`、`tool`、`arguments`、`timeout_ms` | 通用 Native Tool 入口 |
| `remote_shell` | `host_id`、`command`、`shell`、`working_dir`、`environment`、`timeout_ms`、`max_output_size` | 同步 Shell |
| `remote_shell_start` | 同 `remote_shell`，另有 `interactive` | 异步 Shell 任务 |
| `remote_read_file` | `host_id`、`path`、`offset`、`limit` | 按行读取文件 |
| `remote_write_file` | `host_id`、`path`、`content`、`mode` | 原子写入文件 |
| `remote_grep` | `host_id`、`pattern`、`path`、`recursive`、`include`、`exclude`、`max_results` | 正则搜索 |
| `remote_find` | `host_id`、`path`、`name`、`type`、`max_depth`、`max_results` | 查找路径 |
| `remote_list_dir` | `host_id`、`path`、`recursive` | 目录列表 |
| `remote_system_info` | `host_id` | 系统信息 |
| `remote_task_status` | `host_id`、`task_id` | 任务状态 |
| `remote_task_output` | `host_id`、`task_id`、`stream`、`offset`、`limit` | 分段读取输出 |
| `remote_task_input` | `host_id`、`task_id`、`data` | 写入 stdin |
| `remote_task_cancel` | `host_id`、`task_id` | 取消任务 |

正常结果在 `content` 中返回可读摘要与格式化 JSON 文本，并在 `structuredContent` 中返回结构化对象。远程错误、未 READY 主机、参数错误都映射为 MCP Tool Error（`isError=true`，文本以 `ERROR [CODE]:` 开头），不会包装为成功结果。每次工具调用通过异步队列写入 `operations` 审计表，不记录参数、环境变量值、Token 或完整命令输出。

Native Tool 参数约定：

- `read_file` 的 `offset` 为 1 起始行号，`limit` 为行数（默认 200，最大 2000，单次返回最多 4 MiB）。
- `grep` 的 `pattern` 为 Go RE2 正则；跳过二进制文件和符号链接；`include`/`exclude` 按文件或目录基本名做 glob 匹配；单行匹配内容超过 4096 字节时截断。
- `write_file`、`edit_file` 使用同目录临时文件加 `rename` 原子替换；`edit_file` 要求 `old_text` 恰好出现一次。
- `find` 的 `max_depth=0` 表示不限制深度；根路径本身匹配条件时包含在结果中。
- `ps` 的 `sort` 支持 `pid`、`cpu`、`mem`、`name`；`cpu_time_ms` 按 Linux `USER_HZ=100` 换算。
- `kill` 拒绝 `pid<=1` 与 Agent 自身；可传 `start_identity`（来自 `ps` 的 `start_time_ticks`）校验目标进程身份。
- `git_status`、`git_diff` 直接执行 `git` 二进制，不经过 shell；远程未安装 `git` 时返回 `TOOL_EXECUTION_FAILED`。

## Remote Agent API

Base URL：`http://127.0.0.1:18765/api/v1`。所有接口（包括 `/health`）都要求 `Authorization: Bearer <agent-token>`；支持 `X-Request-ID` 请求追踪；请求体默认上限 8 MiB。统一响应信封：

```json
{
  "request_id": "req-001",
  "success": true,
  "data": {},
  "error": null,
  "timestamp": "2026-12-22T14:00:00Z"
}
```

错误码：`INVALID_ARGUMENT`、`UNAUTHORIZED`、`TOOL_NOT_FOUND`、`TOOL_EXECUTION_FAILED`、`PERMISSION_DENIED`、`TASK_NOT_FOUND`、`TASK_TIMEOUT`、`RESOURCE_LIMIT`、`INTERNAL_ERROR`、`PROTOCOL_VERSION_UNSUPPORTED`。HTTP 状态码映射：400、401、403、404、408、429、500。

| Method | Path | 功能 |
| --- | --- | --- |
| `GET` | `/api/v1/health` | 健康检查、版本、协议版本、OS/架构 |
| `GET` | `/api/v1/info` | Agent 与系统信息、限额 |
| `GET` | `/api/v1/tools` | Native Tool 定义 |
| `POST` | `/api/v1/tools/execute` | 执行 Native Tool |
| `POST` | `/api/v1/shell/execute` | 同步 Shell（`interactive=true` 返回 `INVALID_ARGUMENT`，交互式请使用任务接口） |
| `POST` | `/api/v1/tasks` | 创建异步 Shell 任务 |
| `GET` | `/api/v1/tasks` | 任务列表（`limit` 查询参数） |
| `GET` | `/api/v1/tasks/{id}` | 任务状态 |
| `GET` | `/api/v1/tasks/{id}/output` | 分段读取输出（`stream`、`offset`、`limit`） |
| `POST` | `/api/v1/tasks/{id}/input` | 写入 stdin |
| `POST` | `/api/v1/tasks/{id}/cancel` | 取消任务 |

健康检查通过时要求 `status=ok`、`api_version=v1`、`protocol_version=1`，否则主机不会进入 READY。

## 任务模型与输出存储

- 任务进程使用独立进程组（`setpgid`）；非交互任务使用独立的 stdin/stdout/stderr 管道，交互任务使用 PTY（`creack/pty`）并合并 stdout/stderr 到 stdout 输出流。
- 任务生命周期不绑定 HTTP 请求或 SSH 隧道。SSH 断开、本地服务退出或重连都不会终止远程任务；重新连接后使用原 `task_id` 查询状态并继续读取输出。
- 取消任务向进程组发送 `SIGTERM`，经过 `kill_grace_ms`（默认 3 秒）后发送 `SIGKILL`。超时使用相同流程，最终状态为 `timeout`。
- 输出按 `output_segment_size`（默认 1 MiB）分段写入 `stdout.log`、`stdout.log.1`、`stdout.log.2`……，每流保留字节数不超过 `max_output_size`（默认 1 MiB，单次请求上限 64 MiB）。达到上限后丢弃后续输出并记录 `truncated=true`，已保留的字节和偏移不变。
- `offset` 与 `next_offset` 为逻辑字节偏移；`limit` 默认 64 KiB，上限 1 MiB；`eof=true` 表示读取位置已到达当前末尾且任务已进入终态。
- 任务元数据写入远程 SQLite `tasks` 与 `task_events` 表。Agent 启动时检查非终态任务：`pending` 标记为 `failed`；`running` 任务通过 `/proc/<pid>/stat` 的启动时间（字段 22）与记录的 `process_start_identity` 比对，一致则接管并继续监控，不一致或进程不存在则标记为 `failed`；`cancelling` 任务若进程仍存活则终止并标记为 `cancelled`。
- 被接管的任务在原 Agent 进程退出后已失去输出管道，进程退出时无法取得退出码，最终状态记为 `failed`，`error` 说明退出码未知；重启前的输出文件仍可读取。Agent 优雅停止不会主动杀死任务进程。
- 任务完成时间超过 `task_retention_hours`（默认 168 小时）或终态任务数量超过 `max_tasks_retained`（默认 500）时，旧任务记录及其输出目录被清理。

## 数据存储与保留策略

本地数据库默认位于 `~/.ssh-remote-mcp/data.db`，启用外键、WAL、`busy_timeout=5000`，通过 `schema_migrations` 记录迁移版本。迁移文件位于 `migrations/`：

- `001_init.sql`：`hosts`、`agents`、`connections`、`operations` 及索引。
- `002_task_index.sql`：为 `hosts` 增加 `host_key_fingerprint`，补充 `agents` 索引。
- `remote/001_tasks.sql`、`remote/002_task_index.sql`：远程 `tasks`、`task_events` 及索引。

`connections` 与 `operations` 按 `retention.connections_days`（默认 7 天）和 `retention.operations_days`（默认 30 天）定期清理。删除主机会级联删除其 `agents`、`connections`、`operations` 记录，同时删除本地凭据文件与 Token 文件。

## 安全控制与边界

- 本地服务默认监听 `127.0.0.1:8899`，Agent 默认监听 `127.0.0.1:18765`，均不暴露公网端口。修改为其他地址时 Agent 会记录告警日志。
- 每主机独立 Agent Token，全部 Agent 接口强制 Bearer Token 校验；Token 不写入日志。
- Host Key 严格校验，无 `InsecureIgnoreHostKey` 路径。
- Native Tools 对路径做绝对路径校验与规范化，并通过 `filepath.EvalSymlinks` 解析符号链接后使用 `filepath.Rel` 判断是否位于 `allowed_roots` 内，防止符号链接绕过和字符串前缀绕过；新建文件的路径解析最近存在祖先目录。默认 `allowed_roots` 为 `["/"]`（SSH 用户权限范围内不限制），可在远程配置中收紧。路径校验与文件操作之间存在常规 TOCTOU 窗口，当前版本未使用 `openat2` 等内核级约束。
- Shell 命令以 `shell -c command` 方式执行，不将 Native Tool 参数拼接为 Shell 命令；远程用户拥有完整 Shell 权限时属于高权限能力，已通过 `operations` 表审计工具名、主机、请求 ID、耗时与状态。
- 凭据文件、Token 文件、Agent 配置、Token 文件权限为 `0600`，相关目录为 `0700`；日志不记录密码、私钥、Token、环境变量值或完整命令输出。
- 远程任务数据库不保存环境变量值；`environment` 列保留但写入 `NULL`。

## 测试

```bash
go build ./...
go vet ./...
go test ./... -count=1
go test -race ./internal/... ./pkg/... ./tests/integration/ -count=1
```

测试组成：

- 各包单元测试：协议信封、配置、SQLite 迁移与仓储、路径边界与符号链接、Schema 校验、输出分段与截断、同步 Shell、任务生命周期/取消/超时/PTY/接管、13 个 Native Tools、凭据与 Host Key 校验、远程 HTTP 客户端、Agent 部署配置与启动命令、主机管理与凭据存储、MCP 工具注册与错误映射。
- `internal/ssh/integration_test.go`：在测试进程内启动真实 `x/crypto/ssh` 服务端（含 SFTP 与 `direct-tcpip`），验证连接单飞、Exec、SFTP 上传与 SHA256 校验、隧道转发、Keepalive、断线回调与清理。
- `tests/integration/agent_http_test.go`：真实 Agent HTTP 栈（`httptest` + 真实运行时、工具、Shell、任务）验证认证、信封、工具、同步/异步任务、输入、取消、超时、截断与分页。
- `tests/integration/agent_process_test.go`：构建并运行真实 `remote_tool` 进程，验证单实例锁、`SIGKILL` 后重启接管任务、优雅退出。
- `tests/integration/local_api_test.go`：本地管理 API、MCP 握手、持久化重启与异步审计写入。
- `tests/integration/e2e_ssh_test.go`：真实 SSH 主机端到端测试，需设置环境变量；未设置时自动跳过。凭据只从环境变量读取，不写入代码或测试输出。

真实 SSH 端到端测试的运行方式：

```bash
SSH_TEST_HOST=<host> \
SSH_TEST_PORT=22 \
SSH_TEST_USER=root \
SSH_TEST_PASSWORD=<password> \
go test ./tests/integration/ -run TestSSHEndToEnd -count=1 -v -timeout 300s
```

可选环境变量：`SSH_TEST_KEY_PATH`（私钥认证）、`SSH_TEST_KNOWN_HOSTS`（覆盖 known_hosts 路径）、`SSH_TEST_FINGERPRINT`（固定 Host Key 指纹）、`SSH_TEST_BINARIES_DIR`（指定 Agent 二进制目录）。该测试覆盖添加主机、自动部署并连接、grep/find/文件工具、同步 Shell、异步任务在 SSH 断线重连后继续运行、进程组取消、超时、stdin 与 PTY 输入、输出截断、重启持久化、破坏性升级回滚和主机删除。

真实主机验证记录（2026-12-22）：在 `linux/amd64` Linux 主机（内核 6.8，OpenSSH）上，上述端到端测试通过；`go test ./...`、`go vet ./...` 与 `-race` 测试通过。`linux/arm64` 二进制已交叉编译，但未在真实 arm64 主机上运行验证。`windows/amd64` 与 `windows/arm64` 版 `ssh-remote-mcp.exe` 已交叉编译并打包为 zip，未在 Windows 主机上实际运行验证。

## 与设计文档的实现差异

以下为实现过程中采用的最小必要调整，协议字段保持与设计文档兼容：

- 本地 `hosts` 表增加 `host_key_fingerprint` 列用于固定 Host Key 指纹（`migrations/002_task_index.sql`）。
- 本地 `operations.host_id` 允许 `NULL`：`ssh_list_hosts` 等不绑定单个主机的调用无法满足原 `NOT NULL` 外键约束；主机相关记录仍通过外键级联删除。
- 远程 `tasks` 表扩展列：`shell`、`interactive`、`error`、`max_output_size`、`stdout_truncated`、`stderr_truncated`；`environment` 列保留但不写入。任务输出 `eof` 由终态与读取位置共同决定，并返回 `truncated` 字段。
- 输出文件采用分段命名 `stdout.log`、`stdout.log.1`……，达到上限后停止写入并标记截断，不删除已保留内容。
- 远程 API 增加 `GET /api/v1/tasks` 列表接口，其余路径与字段与设计一致。
- WebSocket `/events` 未实现，HTTP 轮询为唯一任务输出方式；事件类型常量保留在 `pkg/protocol/event.go`。
- MCP 传输使用 mcp-go 的无状态 Streamable HTTP 模式，不返回会话 ID。
- SSH `known_hosts` 校验按主机已记录的密钥类型设置 `HostKeyAlgorithms`，避免服务器优先提供未记录的密钥类型时误报密钥不匹配。
- `ssh_add_host` 除 `host_config` 外不增加其他工具参数；`auth_ref` 支持的三种引用格式见上文。`hosts` 响应包含 `auth_ref` 引用字符串，不包含凭据正文。
- `kill` 工具增加可选参数 `start_identity`，结果包含目标进程启动身份；`ps` 结果包含 `start_time_ticks` 供该参数使用。
- Agent 重启后接管的任务在进程退出时记为 `failed` 且退出码为空，原因见任务模型一节。
- 远程 Shell 同步接口不接受 `interactive=true`；交互式程序通过 `POST /api/v1/tasks` 的 `interactive` 字段使用 PTY。
- Agent 安装失败回滚时，`/agent/install` 返回错误并说明已回滚；主机状态随后可通过 `ssh_connect` 或 `agent/status` 刷新为 READY。

## 开发进度

| 阶段 | 状态 | 说明 |
| --- | --- | --- |
| 阶段一：工程基础 | 完成 | 两个可执行程序、配置、日志、优雅退出、SQLite 迁移与仓储；主机配置重启恢复已测试 |
| 阶段二：SSH 和主机管理 | 完成 | 密码/私钥/Agent 认证、Host Key 校验、连接单飞、Keepalive、SFTP 上传校验、动态端口转发；进程内真实 SSH 服务端集成测试与真实主机测试通过 |
| 阶段三：Remote Tool Agent | 完成 | 统一 HTTP API、Bearer 认证、健康与信息接口、架构识别、安装/启动/停止/状态、升级备份与回滚；真实主机自动部署验证通过 |
| 阶段四：Native Tools | 完成 | 13 个 Native Tools、Schema 校验、路径边界与符号链接检查；单元测试与真实主机调用通过 |
| 阶段五：Shell 和任务系统 | 完成（不含 WebSocket） | 同步 Shell、异步任务、stdout/stderr 分离、stdin、PTY、输出分段分页、持久化、超时、进程组取消、Agent 重启接管；断线重连真实主机验证通过 |
| 阶段六：MCP 集成 | 完成 | 19 个 MCP 工具、Streamable HTTP、错误映射、审计；真实主机 MCP 端到端验证通过 |
| 阶段七：测试和发布 | 部分完成 | 单元/集成/端到端测试、race 检查、Linux amd64/arm64 与 Windows amd64/arm64 本地服务构建、Linux Agent 双架构构建、Linux tar.gz 与 Windows zip 打包脚本、README 与配置示例已完成；多主机并发未在真实多台主机上验证，arm64 与 Windows 二进制未在对应硬件/系统上运行验证 |
