# SSH Remote MCP 技术设计与开发任务说明

**文档版本：** 1.0\
**状态：** 待实现\
**目标读者：** 负责代码实现的开发 Agent\
**项目名称：** SSH Remote MCP

------------------------------------------------------------------------

## 1. 项目目标

实现一个本地 MCP Server，通过 SSH 连接一台或多台 Linux
主机，在远程主机上自动部署并启动 `remote_tool` Agent。本地 MCP Server
通过 SSH Local Port Forwarding 建立到远程 Agent 的 HTTP 通道，将 MCP
工具调用转发给远程 Agent 执行，并将结构化结果返回 MCP Client。

系统由两个独立 Go 可执行程序组成：

1.  `ssh-remote-mcp`：本地 MCP Server，负责 MCP 协议、SSH
    连接管理、Agent 部署、端口转发、配置持久化和请求路由。
2.  `remote_tool`：远程 Linux Agent，负责工具注册、Linux
    文件与系统操作、Shell 执行、异步任务和结果管理。

### 1.1 已确定的技术选型

  项目                      选型
  ------------------------- ---------------------------------------------
  开发语言                  Go
  MCP 传输                  Streamable HTTP
  本地监听端口              8899
  远程 Agent 通信           HTTP REST
  远程事件通信              WebSocket，MVP 可后置
  SSH                       `golang.org/x/crypto/ssh`
  文件传输                  SFTP
  本地持久化                SQLite
  远程任务元数据            SQLite
  远程任务输出              文件分段存储
  Linux 执行模型            Hybrid：Native Tools + Shell + Task Runtime
  远程 Agent 默认端口       18765
  远程 Agent 默认监听地址   `127.0.0.1`

### 1.2 核心设计约束

-   SSH 负责远程认证、部署、启动、管理和隧道建立。
-   Linux 操作统一由远程 `remote_tool` 执行，本地 MCP Server
    不直接执行远程 Linux 命令。
-   远程 Agent 默认只监听远程主机的 `127.0.0.1:18765`，不暴露公网端口。
-   每台主机使用独立的 SSH 连接、隧道和 Agent Token。
-   SSH 连接成功不代表 Agent 可用；只有 SSH、Agent、Tunnel 和 HTTP
    健康检查全部通过，主机才处于 `READY`。
-   远程任务不能绑定到单次 HTTP 请求的 Context 生命周期。客户端断开或
    SSH 隧道断开时，任务默认继续运行。
-   配置、任务、输出和日志需要设置容量限制及保留策略。
-   所有执行接口必须有超时、输出大小和并发限制。

------------------------------------------------------------------------

## 2. 总体架构

``` text
MCP Client
    |
    | MCP Streamable HTTP
    v
ssh-remote-mcp :8899
    |
    +-- MCP Server / Tool Handlers
    +-- Host Manager
    +-- SSH Manager
    +-- SFTP Client
    +-- Agent Manager
    +-- Tunnel Manager
    +-- Remote HTTP Client
    +-- Task Mapping
    +-- SQLite Storage
    |
    | HTTP over SSH Local Port Forward
    v
127.0.0.1:{dynamic_local_port}
    |
    | SSH encrypted channel
    v
Remote Linux:127.0.0.1:18765
    |
    v
remote_tool
    |
    +-- HTTP API
    +-- Authentication Middleware
    +-- Tool Registry
    +-- Native Tool Executor
    +-- Shell Executor
    +-- Process Manager
    +-- Task Manager
    +-- Remote SQLite
    +-- Output File Store
```

### 2.1 端口和路由

本地服务统一监听 `127.0.0.1:8899`：

``` text
POST   /mcp

GET    /api/v1/hosts
POST   /api/v1/hosts
GET    /api/v1/hosts/{id}
PUT    /api/v1/hosts/{id}
DELETE /api/v1/hosts/{id}

POST   /api/v1/hosts/{id}/connect
POST   /api/v1/hosts/{id}/disconnect
GET    /api/v1/hosts/{id}/status

POST   /api/v1/hosts/{id}/agent/install
POST   /api/v1/hosts/{id}/agent/start
POST   /api/v1/hosts/{id}/agent/stop
GET    /api/v1/hosts/{id}/agent/status
```

远程 Agent 监听
`127.0.0.1:18765`。本地为每个已连接主机分配独立可用端口，例如：

``` text
127.0.0.1:28765 -> SSH Tunnel -> remote 127.0.0.1:18765
127.0.0.1:28766 -> SSH Tunnel -> remote 127.0.0.1:18765
```

本地端口必须动态分配，不能假定固定端口始终可用。端口分配成功后，将监听器生命周期绑定到对应
SSH 连接。

------------------------------------------------------------------------

## 3. 进程启动和主机连接生命周期

### 3.1 本地进程启动

1.  读取配置文件和环境变量。
2.  创建数据目录、日志目录和运行时目录。
3.  初始化 SQLite，执行数据库迁移。
4.  初始化 Host Manager、SSH Manager、Agent Manager 和 Remote Client。
5.  注册稳定的 MCP Tools。
6.  启动 HTTP Server，监听 `127.0.0.1:8899`。
7.  加载已保存主机配置。
8.  对 `auto_connect=true` 的主机执行连接流程；其他主机等待用户调用
    `ssh_connect`。
9.  收到退出信号时停止接受新请求，关闭隧道和 SSH
    连接，等待可安全结束的任务并关闭数据库。

### 3.2 连接流程

``` text
ssh_connect(host_id)
    |
    v
加载主机配置和认证凭据
    |
    v
建立 SSH 连接并校验 Host Key
    |
    v
识别远程 OS 和 CPU 架构
    |
    v
检查 remote_tool 是否存在
    |
    +-- 不存在/版本不匹配 --> SFTP 上传二进制并校验 SHA256
    |
    v
检查或启动 remote_tool
    |
    v
建立 SSH Local Port Forward
    |
    v
通过本地转发地址调用 /api/v1/health
    |
    v
校验 Agent API/协议版本
    |
    v
Host READY
```

### 3.3 状态模型

SSH 状态和 Agent 状态分开管理。

SSH 状态：

-   `disconnected`
-   `connecting`
-   `connected`
-   `error`

Agent 状态：

-   `unknown`
-   `not_installed`
-   `installed`
-   `starting`
-   `running`
-   `unhealthy`
-   `error`

最终主机可用条件：

``` go
ready := sshConnected &&
    agentRunning &&
    tunnelReady &&
    healthCheckPassed
```

READY
应根据运行时状态推导，不应只依赖数据库中的持久化状态。数据库中的状态用于记录最近一次观测结果。

------------------------------------------------------------------------

## 4. SSH 管理设计

建议目录：

``` text
internal/ssh/
    manager.go
    client.go
    auth.go
    tunnel.go
    sftp.go
    keepalive.go
    known_hosts.go
```

核心接口：

``` go
type Manager interface {
    Connect(ctx context.Context, hostID string) (*Connection, error)
    Disconnect(hostID string) error
    GetConnection(hostID string) (*Connection, error)
    IsConnected(hostID string) bool
}

type Connection struct {
    HostID      string
    Client      *ssh.Client
    ConnectedAt time.Time
    Tunnel      *Tunnel
    // 内部使用互斥锁保护连接和隧道状态
}
```

要求：

-   支持私钥认证、SSH Agent、密码认证；Keyboard Interactive
    可作为后续扩展。
-   支持 `known_hosts` 校验或显式 Host Key
    指纹校验，禁止默认无条件接受未知主机密钥。
-   SSH 私钥不上传到远程主机。
-   SSH 连接和隧道具备超时、Keepalive、断线检测和清理逻辑。
-   同一 host_id 不得并发创建重复连接；连接创建需要 singleflight
    或等效并发控制。
-   SFTP 上传应写入临时文件，完成校验后再原子替换。
-   隧道断开时更新运行时状态；重连后重新检查 Agent 和健康状态。
-   SSH 重连不得默认终止远程仍在运行的任务。

------------------------------------------------------------------------

## 5. Remote Agent 部署和进程管理

### 5.1 远程目录

``` text
~/.remote_tool/
    bin/remote_tool
    config/config.yaml
    config/token
    data/remote_tool.db
    data/tasks/{task_id}/stdout.log
    data/tasks/{task_id}/stderr.log
    logs/agent.log
    runtime/agent.pid
```

目录权限应限制为 SSH 用户可访问。Token 文件权限建议为
`0600`，目录权限建议为 `0700`。

### 5.2 架构识别

通过 SSH 执行只读环境探测：

``` bash
uname -s
uname -m
```

至少支持：

-   `linux/amd64`
-   `linux/arm64`

其他架构在没有对应构建产物时返回明确错误，不得上传不匹配二进制。

### 5.3 安装步骤

1.  获取本地发布目录中的对应架构二进制。
2.  通过 SFTP 上传到远程临时路径。
3.  校验 SHA256。
4.  设置可执行权限。
5.  原子替换安装路径中的二进制。
6.  写入配置和独立 Agent Token。
7.  启动 Agent。
8.  建立 SSH Tunnel。
9.  调用健康检查并校验版本。

升级应保留上一版本二进制或备份文件；新版本健康检查失败时回滚。

### 5.4 启动和监督

Agent 默认以 SSH 用户身份运行，不主动申请 root。首版可通过 SSH
后台启动并记录 PID；需要处理 PID
文件过期、重复启动和进程异常退出。后续可增加 systemd --user 监督后端。

Agent 不应依赖 SSH
会话关闭而退出。实现时必须验证所采用的后台启动方式确实完成
stdin/stdout/stderr 脱离和进程会话隔离。

------------------------------------------------------------------------

## 6. Remote Tool HTTP API 协议

### 6.1 通用约定

-   Base URL：`http://127.0.0.1:18765/api/v1`
-   Content-Type：`application/json`
-   认证：`Authorization: Bearer <agent-token>`
-   请求追踪：`X-Request-ID`
-   时间格式：RFC3339
-   请求体和响应体使用 UTF-8 JSON。
-   所有 API 设置请求超时和最大请求体大小。

统一响应：

``` json
{
  "request_id": "req-001",
  "success": true,
  "data": {},
  "error": null,
  "timestamp": "2026-12-22T14:00:00Z"
}
```

错误响应：

``` json
{
  "request_id": "req-001",
  "success": false,
  "data": null,
  "error": {
    "code": "TOOL_EXECUTION_FAILED",
    "message": "Permission denied",
    "details": {}
  },
  "timestamp": "2026-12-22T14:00:00Z"
}
```

错误码至少包括：

-   `INVALID_ARGUMENT`
-   `UNAUTHORIZED`
-   `TOOL_NOT_FOUND`
-   `TOOL_EXECUTION_FAILED`
-   `PERMISSION_DENIED`
-   `TASK_NOT_FOUND`
-   `TASK_TIMEOUT`
-   `RESOURCE_LIMIT`
-   `INTERNAL_ERROR`
-   `PROTOCOL_VERSION_UNSUPPORTED`

### 6.2 API 清单

  Method   Path                   功能
  -------- ---------------------- ------------------------
  GET      `/health`              健康检查
  GET      `/info`                Agent 和系统信息
  GET      `/tools`               获取工具定义
  POST     `/tools/execute`       执行 Native Tool
  POST     `/shell/execute`       同步 Shell
  POST     `/tasks`               创建异步任务
  GET      `/tasks/{id}`          查询任务
  GET      `/tasks/{id}/output`   分段读取输出
  POST     `/tasks/{id}/input`    写入 stdin
  POST     `/tasks/{id}/cancel`   取消任务
  GET      `/events`              WebSocket 事件，可后置

### 6.3 工具执行请求

`POST /api/v1/tools/execute`

``` json
{
  "request_id": "req-001",
  "tool": "grep",
  "arguments": {
    "pattern": "ERROR",
    "path": "/var/log",
    "recursive": true,
    "include": "*.log",
    "max_results": 100
  },
  "timeout_ms": 30000
}
```

### 6.4 工具执行响应

``` json
{
  "request_id": "req-001",
  "success": true,
  "data": {
    "tool": "grep",
    "exit_code": 0,
    "result": {
      "matches": [
        {
          "file": "/var/log/app.log",
          "line": 120,
          "content": "ERROR connection failed"
        }
      ],
      "total": 1
    }
  },
  "error": null,
  "timestamp": "2026-12-22T14:00:00Z"
}
```

### 6.5 异步任务协议

创建任务：

`POST /api/v1/tasks`

``` json
{
  "type": "shell",
  "command": "python3 train.py",
  "working_dir": "/workspace/project",
  "timeout_ms": 3600000,
  "environment": {
    "CUDA_VISIBLE_DEVICES": "0"
  }
}
```

响应：

``` json
{
  "success": true,
  "data": {
    "task_id": "task-123",
    "status": "running"
  }
}
```

任务状态：

-   `pending`
-   `running`
-   `cancelling`
-   `completed`
-   `failed`
-   `cancelled`
-   `timeout`

输出读取：

`GET /api/v1/tasks/{id}/output?stream=stdout&offset=0&limit=65536`

``` json
{
  "success": true,
  "data": {
    "task_id": "task-123",
    "stream": "stdout",
    "offset": 0,
    "next_offset": 256,
    "content": "Epoch 1/100 ...",
    "eof": false
  }
}
```

`offset` 和 `next_offset`
使用字节偏移。输出读取必须支持分页、截断标记和文件轮转策略。

交互输入：

`POST /api/v1/tasks/{id}/input`

``` json
{
  "data": "continue\n"
}
```

取消任务：

`POST /api/v1/tasks/{id}/cancel`

``` json
{
  "success": true,
  "data": {
    "task_id": "task-123",
    "status": "cancelling"
  }
}
```

注意：交互式 Shell/REPL 需要 PTY 或明确的 stdin
管道实现。普通非交互命令不应默认分配
PTY。取消任务需要终止对应进程组，而不只是终止 shell 父进程。

### 6.6 WebSocket 事件

WebSocket 可在 MVP 之后实现。事件至少包括：

-   `task.started`
-   `task.stdout`
-   `task.stderr`
-   `task.input_required`
-   `task.completed`
-   `task.failed`
-   `task.cancelled`
-   `task.timeout`

事件应包含单调递增的 `event_id`，支持断线后根据游标补偿读取。HTTP
轮询必须作为不依赖 WebSocket 的基础能力保留。

------------------------------------------------------------------------

## 7. Linux Hybrid 工具体系

### 7.1 执行层次

1.  Native Tools：结构化文件、搜索、系统和进程操作。
2.  Shell Executor：复杂命令、脚本和系统工具调用。
3.  Task Runtime：异步进程、交互式进程、输入输出和取消。

所有执行路径共享统一的权限检查、超时、输出限制、审计和任务上下文。

### 7.2 Native Tool 首期清单

  ---------------------------------------------------------------------------------------------------------
  工具                    参数                                                      结果
  ----------------------- --------------------------------------------------------- -----------------------
  `grep`                  pattern、path、recursive、include、exclude、max_results   匹配文件、行号、内容

  `find`                  path、name、type、max_depth                               路径列表

  `read_file`             path、offset、limit                                       文件内容

  `write_file`            path、content、mode                                       写入结果

  `edit_file`             path、old_text、new_text                                  修改结果

  `list_dir`              path、recursive                                           目录信息

  `file_stat`             path                                                      文件属性

  `ps`                    filter、sort、limit                                       进程列表

  `kill`                  pid、signal                                               进程操作结果

  `system_info`           无                                                        系统信息

  `disk_usage`            path                                                      磁盘使用信息

  `git_status`            path                                                      仓库状态

  `git_diff`              path、target                                              Diff
  ---------------------------------------------------------------------------------------------------------

优先使用 Go 标准库和结构化系统调用。`rg`、`fd`
等外部程序可以作为可选加速后端，必须检测依赖并提供降级行为。

### 7.3 Tool 接口

``` go
type Tool interface {
    Name() string
    Description() string
    InputSchema() json.RawMessage
    Execute(
        ctx context.Context,
        args json.RawMessage,
    ) (*ToolResult, error)
}

type ToolResult struct {
    Success  bool            `json:"success"`
    Data     json.RawMessage `json:"data,omitempty"`
    Error    *ToolError      `json:"error,omitempty"`
    Metadata ToolMetadata    `json:"metadata"`
}

type ToolError struct {
    Code    string `json:"code"`
    Message string `json:"message"`
}

type ToolMetadata struct {
    DurationMs int64 `json:"duration_ms"`
    Truncated  bool  `json:"truncated"`
}
```

Tool Registry 负责注册、查询、Schema
校验和执行分发。工具执行实现不得依赖 MCP SDK 类型。

### 7.4 Shell 执行要求

Shell 请求字段：

``` go
type ShellRequest struct {
    Command       string            `json:"command"`
    Shell         string            `json:"shell,omitempty"`
    WorkingDir    string            `json:"working_dir,omitempty"`
    Environment   map[string]string `json:"environment,omitempty"`
    TimeoutMs     int64             `json:"timeout_ms"`
    MaxOutputSize int64             `json:"max_output_size"`
    Interactive   bool              `json:"interactive"`
}
```

实现要求：

-   非交互任务使用 stdout/stderr 独立管道。
-   交互任务使用 PTY 或可持续写入的 stdin 管道。
-   支持工作目录和受控环境变量。
-   使用进程组管理子进程，取消时处理整个进程组。
-   超时、输出上限和并发限制由服务端强制执行。
-   Shell
    命令具有完整远程执行权限时，必须明确标识为高权限能力并记录审计。
-   不得将 Native Tool 的参数通过字符串拼接转换成 Shell 命令。

------------------------------------------------------------------------

## 8. MCP Tools 设计

MCP Server 注册稳定的工具集合。首期建议：

### 8.1 SSH 管理

  Tool                参数          功能
  ------------------- ------------- ------------------------
  `ssh_add_host`      host_config   添加主机
  `ssh_list_hosts`    无            列出主机
  `ssh_remove_host`   host_id       删除配置
  `ssh_connect`       host_id       连接并确保 Agent READY
  `ssh_disconnect`    host_id       断开连接
  `ssh_status`        host_id       查看状态

### 8.2 Linux 操作

  Tool                   参数                            功能
  ---------------------- ------------------------------- ------------------
  `remote_execute`       host_id、tool、arguments        通用 Native Tool
  `remote_shell`         host_id、command、timeout_ms    同步 Shell
  `remote_shell_start`   host_id、command、working_dir   异步 Shell
  `remote_read_file`     host_id、path、offset、limit    文件读取
  `remote_write_file`    host_id、path、content          文件写入
  `remote_grep`          host_id、pattern、path          搜索
  `remote_find`          host_id、path、name             查找
  `remote_list_dir`      host_id、path                   目录列表
  `remote_system_info`   host_id                         系统信息

### 8.3 任务管理

  -----------------------------------------------------------------------------------------
  Tool                    参数                                      功能
  ----------------------- ----------------------------------------- -----------------------
  `remote_task_status`    host_id、task_id                          状态

  `remote_task_output`    host_id、task_id、stream、offset、limit   输出

  `remote_task_input`     host_id、task_id、data                    输入

  `remote_task_cancel`    host_id、task_id                          取消
  -----------------------------------------------------------------------------------------

MCP Tool Handler 的统一流程：

``` text
MCP Request
 -> 参数校验
 -> Host Manager 获取主机
 -> 检查 READY
 -> Remote HTTP Client
 -> SSH Tunnel
 -> Remote Tool API
 -> Tool Registry
 -> Tool Execute
 -> JSON Response
 -> MCP CallToolResult
```

远程错误映射为 MCP Tool
Error，不能将失败结果包装成普通成功文本。对于正常执行结果，返回可读摘要和结构化
JSON 内容。

------------------------------------------------------------------------

## 9. SQLite 数据模型

### 9.1 本地数据库

路径：`~/.ssh-remote-mcp/data.db`

`hosts`：

``` sql
CREATE TABLE hosts (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    host TEXT NOT NULL,
    port INTEGER NOT NULL DEFAULT 22,
    username TEXT NOT NULL,
    auth_type TEXT NOT NULL,
    auth_ref TEXT,
    remote_agent_port INTEGER NOT NULL DEFAULT 18765,
    auto_connect INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL
);
```

`agents`：

``` sql
CREATE TABLE agents (
    id TEXT PRIMARY KEY,
    host_id TEXT NOT NULL UNIQUE,
    version TEXT,
    status TEXT NOT NULL DEFAULT 'unknown',
    install_path TEXT,
    last_health_at DATETIME,
    updated_at DATETIME NOT NULL,
    FOREIGN KEY(host_id) REFERENCES hosts(id) ON DELETE CASCADE
);
```

`connections`：

``` sql
CREATE TABLE connections (
    id TEXT PRIMARY KEY,
    host_id TEXT NOT NULL,
    status TEXT NOT NULL,
    local_port INTEGER,
    connected_at DATETIME,
    disconnected_at DATETIME,
    error TEXT,
    FOREIGN KEY(host_id) REFERENCES hosts(id) ON DELETE CASCADE
);
```

`operations`：

``` sql
CREATE TABLE operations (
    id TEXT PRIMARY KEY,
    host_id TEXT NOT NULL,
    tool_name TEXT NOT NULL,
    request_id TEXT,
    status TEXT NOT NULL,
    started_at DATETIME NOT NULL,
    duration_ms INTEGER,
    error TEXT,
    FOREIGN KEY(host_id) REFERENCES hosts(id) ON DELETE CASCADE
);
```

### 9.2 远程任务数据库

远程 Agent 使用独立 SQLite 保存任务元数据：

``` sql
CREATE TABLE tasks (
    id TEXT PRIMARY KEY,
    type TEXT NOT NULL,
    status TEXT NOT NULL,
    command TEXT,
    working_dir TEXT,
    pid INTEGER,
    process_start_identity TEXT,
    exit_code INTEGER,
    stdout_path TEXT,
    stderr_path TEXT,
    created_at DATETIME NOT NULL,
    started_at DATETIME,
    finished_at DATETIME,
    timeout_ms INTEGER
);

CREATE TABLE task_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id TEXT NOT NULL,
    event_type TEXT NOT NULL,
    payload TEXT,
    created_at DATETIME NOT NULL,
    FOREIGN KEY(task_id) REFERENCES tasks(id) ON DELETE CASCADE
);
```

任务恢复时不能只凭 PID
关联进程，需要校验进程启动时间或其他进程身份信息，避免 PID
复用导致误关联。

### 9.3 数据库实现约束

-   使用数据库迁移，不在每次启动时直接覆盖表结构。
-   启用 SQLite 外键约束。
-   启用 WAL。
-   设置 busy timeout。
-   为频繁查询字段创建索引。
-   凭据不以明文保存在 SQLite。
-   `auth_ref` 只保存凭据引用，不保存私钥正文或密码。
-   审计日志默认不记录 Token、密码、完整环境变量和敏感文件内容。
-   为历史连接和操作记录设置清理策略。

------------------------------------------------------------------------

## 10. Go 工程目录

``` text
ssh-remote-mcp/
├── cmd/
│   ├── ssh-remote-mcp/main.go
│   └── remote_tool/main.go
├── internal/
│   ├── app/
│   │   ├── app.go
│   │   └── lifecycle.go
│   ├── mcp/
│   │   ├── server.go
│   │   ├── handler.go
│   │   └── tools/
│   │       ├── ssh.go
│   │       ├── remote.go
│   │       └── task.go
│   ├── host/
│   │   ├── manager.go
│   │   ├── model.go
│   │   └── state.go
│   ├── ssh/
│   │   ├── manager.go
│   │   ├── client.go
│   │   ├── auth.go
│   │   ├── tunnel.go
│   │   ├── sftp.go
│   │   └── keepalive.go
│   ├── agent/
│   │   ├── manager.go
│   │   ├── installer.go
│   │   ├── launcher.go
│   │   ├── health.go
│   │   └── version.go
│   ├── remote/
│   │   ├── client.go
│   │   ├── transport.go
│   │   ├── protocol.go
│   │   └── websocket.go
│   ├── runtime/
│   │   ├── registry.go
│   │   ├── executor.go
│   │   ├── context.go
│   │   ├── shell.go
│   │   ├── process.go
│   │   └── task.go
│   ├── tools/
│   │   ├── grep/
│   │   ├── find/
│   │   ├── file/
│   │   ├── system/
│   │   ├── process/
│   │   └── git/
│   ├── storage/
│   │   ├── sqlite.go
│   │   ├── host_repo.go
│   │   ├── agent_repo.go
│   │   └── operation_repo.go
│   └── config/
│       ├── config.go
│       └── defaults.go
├── pkg/protocol/
│   ├── common.go
│   ├── tool.go
│   ├── task.go
│   └── event.go
├── migrations/
│   ├── 001_init.sql
│   └── 002_task_index.sql
├── configs/config.example.yaml
├── scripts/
│   ├── build.sh
│   └── package.sh
├── tests/
│   ├── unit/
│   ├── integration/
│   └── e2e/
├── go.mod
└── README.md
```

### 10.1 建议依赖

  依赖                             用途
  -------------------------------- ---------------------
  `github.com/mark3labs/mcp-go`    MCP SDK
  `golang.org/x/crypto/ssh`        SSH
  `github.com/pkg/sftp`            SFTP
  `modernc.org/sqlite`             纯 Go SQLite Driver
  `github.com/go-chi/chi/v5`       HTTP Router
  `github.com/gorilla/websocket`   WebSocket
  `github.com/google/uuid`         UUID
  `github.com/rs/zerolog`          结构化日志
  `github.com/stretchr/testify`    测试

实现时锁定依赖版本，并验证 MCP SDK 的 Streamable HTTP 支持、MCP 工具
Schema 定义方式及协议兼容性。

------------------------------------------------------------------------

## 11. 安全要求

本系统允许远程执行 Linux 命令，必须将安全控制纳入基础架构。

### 11.1 认证和网络

-   本地服务默认只监听 `127.0.0.1:8899`。
-   远程 Agent 默认只监听 `127.0.0.1:18765`。
-   每台主机使用独立 Agent Token。
-   Token 通过 SSH 安全传输，不通过普通日志输出。
-   远程 HTTP 请求必须校验 Bearer Token。
-   SSH Host Key 必须校验。
-   不允许无认证公网访问管理 API。

### 11.2 执行权限

-   Agent 默认使用 SSH 用户权限。
-   不主动申请 root。
-   Shell 工具需要明确的权限策略。
-   支持工作目录和文件访问范围配置。
-   Native Tools 对路径进行规范化和访问边界检查。
-   进程管理操作需要校验 PID 和目标进程身份。
-   设置任务超时、并发数、输出大小和磁盘配额。
-   对危险操作提供可配置确认机制。

注意：路径检查需要防止符号链接绕过。不能只使用字符串前缀判断路径是否位于允许目录内。

### 11.3 审计

记录：

-   主机 ID。
-   请求 ID。
-   工具名称。
-   开始时间和耗时。
-   成功或失败。
-   错误码。
-   任务 ID。

默认不记录敏感凭据、Token、环境变量值和完整命令输出。

------------------------------------------------------------------------

## 12. 开发阶段和任务分解

### 阶段一：工程基础

任务：

1.  初始化 Go Module。
2.  建立两个可执行程序入口。
3.  实现日志、配置和优雅退出。
4.  建立 SQLite 迁移机制。
5.  实现 Host Repository、Agent Repository 和 Operation Repository。

验收：

-   两个二进制可独立编译。
-   MCP 服务可以监听 8899。
-   主机配置能够保存并在重启后恢复。
-   数据库迁移可重复执行。

### 阶段二：SSH 和主机管理

任务：

1.  实现私钥认证。
2.  实现 SSH Agent 认证。
3.  实现密码认证。
4.  实现 Host Key 校验。
5.  实现 SSH 连接池。
6.  实现 Keepalive 和断线检测。
7.  实现 SFTP 上传。
8.  实现 Local Port Forward。

验收：

-   能够连接真实 Linux SSH 主机。
-   能够上传文件并校验 SHA256。
-   能够通过本地动态端口访问远程回环地址。
-   断开连接后本地资源得到清理。

### 阶段三：Remote Tool Agent

任务：

1.  实现远程 HTTP Server。
2.  实现 Bearer Token 中间件。
3.  实现 `/health` 和 `/info`。
4.  实现 Agent 版本信息。
5.  实现安装、启动、停止和状态检查。
6.  实现远程数据目录和日志。

验收：

-   能够自动识别目标 Linux 架构。
-   能够自动上传、安装和启动 Agent。
-   能够通过 SSH Tunnel 调用健康检查。
-   不需要远程开放公网端口。

### 阶段四：Native Tools

任务：

1.  实现 Tool Interface。
2.  实现 Tool Registry。
3.  实现 Schema 校验。
4.  实现 grep。
5.  实现 find。
6.  实现 read_file 和 write_file。
7.  实现 list_dir 和 file_stat。
8.  实现 system_info 和 disk_usage。
9.  实现 ps 和 kill。

验收：

-   所有工具通过 HTTP API 调用。
-   参数错误能够返回统一错误码。
-   文件路径权限检查有效。
-   工具返回结构化 JSON。

### 阶段五：Shell 和任务系统

任务：

1.  实现同步 Shell。
2.  实现异步 Shell。
3.  实现 stdout/stderr 分离。
4.  实现 stdin 输入。
5.  实现 PTY 交互。
6.  实现任务状态机。
7.  实现输出分页。
8.  实现任务持久化。
9.  实现超时和取消。
10. 实现 Agent 重启后的任务检查。

验收：

-   能执行普通命令。
-   能执行长时间任务。
-   能获取持续增长的输出。
-   能向交互式程序输入内容。
-   SSH 隧道断开期间远程任务继续运行。
-   重新连接后可以通过原 task_id 查询任务。

### 阶段六：MCP 集成

任务：

1.  注册 SSH 管理工具。
2.  注册 Native Tool 入口。
3.  注册 Shell 工具。
4.  注册 Task 工具。
5.  实现 MCP 与远程错误映射。
6.  实现 MCP Streamable HTTP。

验收：

-   MCP Client 能连接本地服务。
-   能添加 SSH 主机。
-   能连接并初始化 Agent。
-   能通过 MCP 执行 grep、find 和 Shell。
-   能通过 MCP 管理异步任务。

### 阶段七：测试和发布

任务：

1.  单元测试。
2.  SSH 集成测试。
3.  端到端测试。
4.  多主机并发测试。
5.  断线重连测试。
6.  Agent 升级和回滚测试。
7.  Linux amd64/arm64 构建。
8.  安装和发布脚本。
9.  README 和配置文档。

------------------------------------------------------------------------

## 13. MVP 范围和验收用例

### 13.1 MVP 必须实现

本地 MCP Tools：

-   `ssh_add_host`
-   `ssh_list_hosts`
-   `ssh_connect`
-   `ssh_status`
-   `remote_grep`
-   `remote_find`
-   `remote_shell`
-   `remote_shell_start`
-   `remote_task_status`
-   `remote_task_output`
-   `remote_task_cancel`

远程 Agent API：

-   `GET /api/v1/health`
-   `GET /api/v1/info`
-   `GET /api/v1/tools`
-   `POST /api/v1/tools/execute`
-   `POST /api/v1/shell/execute`
-   `POST /api/v1/tasks`
-   `GET /api/v1/tasks/{id}`
-   `GET /api/v1/tasks/{id}/output`
-   `POST /api/v1/tasks/{id}/cancel`

MVP 暂不要求：

-   WebSocket 实时事件。
-   动态 MCP Tool 注册。
-   Web 管理前端。
-   systemd 服务管理。
-   多用户权限体系。
-   复杂插件系统。
-   分布式任务调度。

### 13.2 端到端验收

**用例 A：添加和连接主机**

1.  MCP Client 调用 `ssh_add_host`。
2.  主机配置写入 SQLite。
3.  MCP Client 调用 `ssh_connect`。
4.  本地建立 SSH 连接。
5.  自动检查和安装 remote_tool。
6.  建立 SSH Tunnel。
7.  HTTP 健康检查成功。
8.  `ssh_status` 返回 READY。

**用例 B：远程文件搜索**

1.  MCP Client 调用 `remote_grep`。
2.  本地检查主机 READY。
3.  本地通过 HTTP Tunnel 发送 JSON 请求。
4.  远程 Agent 执行 grep。
5.  返回匹配文件、行号和内容。
6.  MCP Client 获得结构化结果。

**用例 C：长任务和断线恢复**

1.  调用 `remote_shell_start` 启动长任务。
2.  获得 task_id。
3.  读取任务输出。
4.  断开 SSH Tunnel。
5.  远程任务继续运行。
6.  重新建立 SSH 连接和 Tunnel。
7.  使用原 task_id 查询任务。
8.  继续读取剩余输出。

**用例 D：持久化**

1.  添加两台主机。
2.  重启本地 MCP Server。
3.  两台主机配置仍然存在。
4.  手动连接其中一台。
5.  检查 Agent 和隧道状态。
6.  成功执行远程工具。

### 13.3 质量要求

-   所有关键模块具有单元测试。
-   SSH、SFTP、Tunnel 和 Agent 部署具有集成测试。
-   所有远程请求具有超时和错误处理。
-   并发访问同一主机时不重复创建连接。
-   多主机任务和输出严格隔离。
-   数据库操作不阻塞工具执行主流程。
-   所有后台 Goroutine 具有退出条件。
-   通过 `go test ./...`。
-   通过 `go vet ./...`。
-   核心并发模块通过 `go test -race ./...`。

------------------------------------------------------------------------

## 14. 给代码实现 Agent 的执行指令

请依据本设计文档实现项目，不要一次性生成大量未经验证的代码。

执行要求：

1.  先检查当前仓库结构和已有代码，保留已有有效实现。
2.  将本设计文档作为需求基准；如发现接口冲突、SDK
    能力不匹配或实现约束不可行，先记录问题并采用最小必要调整。
3.  先完成阶段一，确保工程可以编译、数据库迁移和基础测试通过。
4.  每完成一个阶段，运行对应单元测试和集成测试。
5.  不允许通过 Mock 测试替代全部真实 SSH 和 HTTP 集成测试。
6.  远程 Agent 和本地 MCP Server 必须是两个可独立构建、运行的二进制。
7.  先实现 HTTP 轮询任务模型，WebSocket 放在后续阶段。
8.  优先完成 MVP 端到端链路，再扩展工具数量。
9.  不得将 SSH 私钥、密码或 Agent Token 写入日志、测试输出或版本库。
10. 每个阶段完成后更新 README、配置示例和开发进度。
11. 遇到不明确的接口设计时，优先保持本文件定义的协议兼容性，不擅自引入新的通信机制。
12. 不得将远程 Shell 命令执行实现为本地 MCP Server 直接执行；所有远程
    Linux 操作必须通过 remote_tool。
13. 不得将任务生命周期绑定到单次 HTTP 请求或 SSH Tunnel 生命周期。
14. 最终交付可编译的两个二进制、数据库迁移、安装脚本、测试代码和完整使用说明。

**第一优先级：实现从 MCP Client 添加 SSH 主机，到自动部署
remote_tool，再通过 HTTP over SSH Tunnel 成功执行一次远程 grep
的完整链路。**

**第二优先级：实现 Shell 异步任务、输出读取、任务取消及 SSH 断线恢复。**

**第三优先级：补齐其他 Native
Tools、WebSocket、升级回滚和生产级安全控制。**
