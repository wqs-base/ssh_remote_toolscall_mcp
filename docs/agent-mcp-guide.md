# Agent 启用与使用 SSH Remote MCP 操作指南

按以下步骤在本地启用 `ssh-remote-mcp`，注册 MCP，连接远程 Linux 主机并调用远程工具和异步任务。所有远程 Linux 操作通过 MCP 工具执行，不直接使用本地 Shell 操作远程主机。

## 环境检查

逐项确认以下条件：

- 本地为 Linux 或 Windows；目标主机为 Linux `amd64` 或 `arm64`。
- 本地端口 `127.0.0.1:8899` 空闲。
- 目标主机 SSH 可达，SSH 用户可读写自己的 home 目录。
- 已取得以下任一项：`known_hosts` 中已记录目标主机密钥，或目标主机 Host Key 的 `SHA256` 指纹。
- MCP 客户端支持 Streamable HTTP（已验证客户端：OpenCode v2.5.1）。

## 步骤一：准备二进制

### Linux

在仓库根目录执行：

```bash
./scripts/build.sh
./dist/ssh-remote-mcp --version
./dist/remote_tool-linux-amd64 --version
```

预期输出：

```text
ssh-remote-mcp 0.1.0 protocol=1 api=v1
remote_tool 0.1.0 protocol=1 api=v1
```

确认 `dist/` 中存在与目标主机架构匹配的 `remote_tool-linux-amd64` 或 `remote_tool-linux-arm64`。从其他目录启动服务时，在配置中把 `agent.binaries_dir` 设为该目录的绝对路径，或设置环境变量 `SSH_REMOTE_MCP_AGENT_BINARIES_DIR`。

已执行 `./scripts/package.sh` 时，直接使用分发文件夹 `release/ssh-remote-mcp-0.1.0-linux-amd64/`（或 `linux-arm64`），执行 `./ssh-remote-mcp --version`。

### Windows

在 PowerShell 中执行：

```powershell
Expand-Archive .\ssh-remote-mcp-0.1.0-windows-amd64.zip -DestinationPath .\ssh-remote-mcp
cd .\ssh-remote-mcp
.\ssh-remote-mcp.exe --version
```

预期输出 `ssh-remote-mcp 0.1.0 protocol=1 api=v1`。确认目录中存在 `ssh-remote-mcp.exe` 以及 `dist\remote_tool-linux-amd64`、`dist\remote_tool-linux-arm64`。不要单独移动 `ssh-remote-mcp.exe`；需要移动时在配置中用绝对路径设置 `agent.binaries_dir`。

已执行 `./scripts/package.sh` 时，直接使用分发文件夹 `release/ssh-remote-mcp-0.1.0-windows-amd64/`（或 `windows-arm64`），在该目录执行 `.\ssh-remote-mcp.exe --version`。

## 步骤二：启动本地 MCP Server

### Linux

前台启动：

```bash
cd /path/to/ssh_remote_mcp
./dist/ssh-remote-mcp --data-dir ~/.ssh-remote-mcp
```

后台启动：

```bash
mkdir -p ~/.ssh-remote-mcp/logs
cd /path/to/ssh_remote_mcp
nohup ./dist/ssh-remote-mcp > ~/.ssh-remote-mcp/logs/stdout.log 2>&1 &
echo $! > ~/.ssh-remote-mcp/ssh-remote-mcp.pid
```

执行健康检查：

```bash
curl -sS http://127.0.0.1:8899/api/v1/health
```

预期返回：

```json
{"request_id":"req-...","success":true,"data":{"listen":"127.0.0.1:8899","protocol_version":1,"status":"ok","version":"0.1.0"},"error":null,"timestamp":"..."}
```

返回 `status: "ok"` 且 `version: "0.1.0"` 时继续步骤三。端口被其他进程占用时，改用 `--listen 127.0.0.1:<port>` 启动，并同步替换后续所有 URL 中的端口。启动失败时查看 `~/.ssh-remote-mcp/logs/ssh-remote-mcp.log` 与 `~/.ssh-remote-mcp/logs/stdout.log`。

### Windows

前台启动：

```powershell
cd .\ssh-remote-mcp
.\ssh-remote-mcp.exe --data-dir "$env:USERPROFILE\.ssh-remote-mcp"
```

后台启动：

```powershell
New-Item -ItemType Directory -Force "$env:USERPROFILE\.ssh-remote-mcp" | Out-Null
$p = Start-Process -FilePath .\ssh-remote-mcp.exe `
  -ArgumentList '--data-dir', "$env:USERPROFILE\.ssh-remote-mcp" `
  -WindowStyle Hidden -PassThru
$p.Id | Set-Content "$env:USERPROFILE\.ssh-remote-mcp\ssh-remote-mcp.pid"
```

执行健康检查：

```powershell
Invoke-RestMethod http://127.0.0.1:8899/api/v1/health
```

PowerShell 中执行下文 `curl` 命令时，改写为 `curl.exe`，或使用 `Invoke-RestMethod`。

## 步骤三：注册 MCP

### OpenCode V2

在项目目录执行：

```bash
cd /path/to/workspace
opencode mcp add ssh-remote-mcp --url http://127.0.0.1:8899/mcp
opencode mcp list
```

全局注册时追加 `--global`。生成的 `opencode.json` 内容为：

```json
{
  "mcp": {
    "servers": {
      "ssh-remote-mcp": {
        "type": "remote",
        "url": "http://127.0.0.1:8899/mcp"
      }
    }
  }
}
```

手工配置时，把以下内容写入项目 `opencode.json` 或全局 `~/.config/opencode/opencode.json(c)`（Windows 为 `%USERPROFILE%\.config\opencode\opencode.json(c)`）：

```jsonc
{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "servers": {
      "ssh-remote-mcp": {
        "type": "remote",
        "url": "http://127.0.0.1:8899/mcp",
        "oauth": false,
        "protocol": "legacy"
      }
    }
  }
}
```

修改配置后在 TUI 中执行 `/reload`，或直接重新执行 `opencode mcp list`。首次执行若输出 `No MCP servers configured`，等待数秒后再次执行。连接成功后输出：

```text
✓ ssh-remote-mcp  connected
```

工具名格式为 `<server>_<tool>`，例如 `ssh-remote-mcp_ssh_connect`、`ssh-remote-mcp_remote_grep`。默认 Code Mode 下通过工具命名空间调用，以客户端实际列出的工具名为准。

### 其他 Streamable HTTP 客户端

按以下参数配置：

| 参数 | 值 |
| --- | --- |
| URL | `http://127.0.0.1:8899/mcp` |
| 传输 | Streamable HTTP（无状态） |
| 请求头 | `Content-Type: application/json`、`Accept: application/json, text/event-stream` |
| 鉴权 | 无 |

不要使用 stdio 子进程方式配置。

### 验证 MCP 连接

执行初始化请求：

```bash
curl -sS -X POST http://127.0.0.1:8899/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"curl","version":"1"}}}'
```

确认返回的 `result.serverInfo` 为 `{"name":"ssh-remote-mcp","version":"0.1.0"}`。

查询工具数量：

```bash
curl -sS -X POST http://127.0.0.1:8899/mcp \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}' \
  | python3 -c "import sys,json; print(len(json.load(sys.stdin)['result']['tools']))"
```

确认输出 `19`。

## 步骤四：添加并连接主机

按 `ssh_add_host` → `ssh_connect` → `ssh_status` 的顺序调用。主机 `ready=true` 之前不调用 `remote_*` 工具。

### 预置凭据（不把密码放入 MCP 参数）

在本地终端执行子命令创建 `credential:<id>` 凭据文件。命令在写入前使用该密码执行一次 SSH 握手验证连通性：

```bash
# 交互输入密码（无回显）
ssh-remote-mcp credential set lab1 --host 192.0.2.10 --port 22 --username ops

# 从标准输入读取密码
printf '%s\n' "$SSH_PASSWORD" | ssh-remote-mcp credential set --stdin --host 192.0.2.10 --username ops lab1

# 从文件导入密码
ssh-remote-mcp credential import --host 192.0.2.10 --username ops lab1 /secure/password.txt

# 列出凭据 ID
ssh-remote-mcp credential list

# 删除凭据
ssh-remote-mcp credential remove lab1
```

- 目标主机 Host Key 使用 `known_hosts`（可用 `--known-hosts` 覆盖）校验；需要固定指纹时追加 `--host-key-fingerprint SHA256:<base64>`。
- 指定数据目录时追加 `--data-dir <dir>`；指定配置文件时追加 `--config <path>`。
- 验证失败时命令退出码为 `1`，不写入或覆盖凭据文件，错误文本不包含密码。
- Windows 将命令中的 `ssh-remote-mcp` 替换为 `.\ssh-remote-mcp.exe`。

### 调用 ssh_add_host

参数示例：

```json
{
  "host_config": {
    "name": "lab-1",
    "host": "192.0.2.10",
    "port": 22,
    "username": "ops",
    "auth_type": "password",
    "auth_ref": "credential:lab1",
    "host_key_fingerprint": "SHA256:<base64>",
    "remote_agent_port": 18765,
    "auto_connect": false
  }
}
```

字段填写规则：

| 字段 | 填写方式 |
| --- | --- |
| `name` | 唯一主机名 |
| `host`、`port`、`username` | 目标主机 SSH 地址、端口、用户名 |
| `host_key_fingerprint` | 填写 `SHA256:<base64>` 或裸 base64；省略时从 `known_hosts` 校验（Linux 默认 `~/.ssh/known_hosts`，Windows 默认 `%USERPROFILE%\.ssh\known_hosts`） |
| `password` | 明文密码；本地写入 `<data_dir>/credentials/<host_id>`，`auth_ref` 记录为 `credential:<host_id>` |
| `password_env` | 本地服务进程环境变量名；与 `password` 二选一 |
| `private_key_path` | 本地私钥绝对路径；与 `password` 二选一。Windows 路径写作 `"C:\\Users\\ops\\.ssh\\id_ed25519"` |
| `auth_ref` + `auth_type` | `auth_type` 填 `password` 或 `key`，`auth_ref` 填 `credential:<id>`、`env:<NAME>` 或 `file:<path>`；使用 `credential:<id>` 前先用 `credential set` 或 `credential import` 创建凭据文件 |
| `auth_type: "agent"` | 使用 `SSH_AUTH_SOCK`；Windows 不使用此方式 |
| `remote_agent_port` | 默认 `18765` |
| `auto_connect` | 需要本地服务启动时自动连接填 `true`，否则 `false` |

记录返回的 `host.id` 作为后续调用的 `host_id`。不要输出密码、私钥或 Token。

`ssh_connect` 报错 `unknown host key for <host>:<port> (fingerprint SHA256:...)` 时，把报错中的指纹写入配置后重试：

```bash
# 主机处于断开状态时执行
curl -sS -X PUT http://127.0.0.1:8899/api/v1/hosts/<host_id> \
  -H 'Content-Type: application/json' \
  -d '{"host_key_fingerprint":"SHA256:<base64>"}'
```

主机已连接时先调用 `ssh_disconnect`。

### 调用 ssh_connect

参数为 `{"host_id": "<host_id>"}`。首次连接自动执行架构探测、上传并校验 `remote_tool`、写入配置与 Token、启动 Agent、建立隧道和健康检查。返回结果中以下字段全部成立时继续后续步骤：

```json
{
  "host_id": "host-...",
  "name": "lab-1",
  "ssh_status": "connected",
  "ssh_connected": true,
  "agent_status": "running",
  "tunnel_ready": true,
  "local_port": 39351,
  "health_check_passed": true,
  "ready": true,
  "agent_version": "0.1.0",
  "install_path": "/home/ops/.remote_tool/bin/remote_tool"
}
```

调用 `ssh_status` 查询单个主机状态，调用 `ssh_list_hosts` 查询全部主机。

## 步骤五：调用远程工具

调用远程工具时传入 `host_id`。检查返回结果：`isError=true` 表示失败，文本以 `ERROR [CODE]:` 开头，按“错误处理对照表”执行对应动作；`isError=false` 时从 `structuredContent` 读取结构化结果。

### 工具与参数

| 工具 | 参数 |
| --- | --- |
| `remote_system_info` | `host_id` |
| `remote_grep` | `host_id`、`pattern`（Go RE2 正则）、`path`（绝对路径）、`recursive`、`include`、`exclude`、`max_results` |
| `remote_find` | `host_id`、`path`、`name`、`type`（`file`/`dir`/`symlink`）、`max_depth`、`max_results` |
| `remote_read_file` | `host_id`、`path`、`offset`（1 起始行号）、`limit`（行数） |
| `remote_write_file` | `host_id`、`path`、`content`、`mode`（八进制字符串） |
| `remote_list_dir` | `host_id`、`path`、`recursive` |
| `remote_execute` | `host_id`、`tool`、`arguments`、`timeout_ms`；`tool` 可填 `edit_file`、`file_stat`、`ps`、`kill`、`disk_usage`、`git_status`、`git_diff` 等 13 个 Native Tool 名称 |
| `remote_shell` | `host_id`、`command`、`shell`、`working_dir`、`environment`、`timeout_ms`、`max_output_size` |
| `remote_shell_start` | 同 `remote_shell`，另有 `interactive` |
| `remote_task_status` | `host_id`、`task_id` |
| `remote_task_output` | `host_id`、`task_id`、`stream`（`stdout`/`stderr`）、`offset`、`limit` |
| `remote_task_input` | `host_id`、`task_id`、`data` |
| `remote_task_cancel` | `host_id`、`task_id` |

`remote_grep` 调用参数示例：

```json
{
  "host_id": "host-...",
  "pattern": "ERROR",
  "path": "/var/log/app",
  "recursive": true,
  "include": "*.log",
  "max_results": 100
}
```

`remote_grep`、`remote_find`、`remote_read_file`、`remote_write_file`、`remote_list_dir`、`remote_system_info` 以及 `remote_execute` 的返回 `structuredContent` 格式：

```json
{
  "tool": "grep",
  "exit_code": 0,
  "result": {"matches": [{"file": "/var/log/app/app.log", "line": 120, "content": "ERROR connection failed"}], "total": 1, "truncated": false},
  "metadata": {"duration_ms": 3, "truncated": false}
}
```

`remote_shell` 返回 `exit_code`、`stdout`、`stderr`、`duration_ms`、`truncated`、`timed_out`。退出码非零时 `isError=false`，按 `exit_code` 判断结果。

路径参数一律填绝对路径。远程 Agent `allowed_roots` 默认 `["/"]`。

## 步骤六：执行与管理异步任务

按以下顺序操作：

1. 调用 `remote_shell_start`，记录返回的 `task_id` 和 `status: "running"`。交互式程序设置 `interactive: true`。
2. 轮询 `remote_task_status`，直到 `status` 进入 `completed`、`failed`、`cancelled`、`timeout` 之一。读取 `exit_code` 与 `error`。
3. 调用 `remote_task_output` 读取输出：`stream` 填 `stdout` 或 `stderr`，首次 `offset=0`，保存返回的 `next_offset`。后续调用把 `offset` 设为上次的 `next_offset`，循环读取直到 `eof=true`。任务运行中 `eof=false` 时继续轮询。
4. 需要输入时调用 `remote_task_input`，`data` 以 `\n` 结尾，例如 `{"host_id":"host-...","task_id":"task-...","data":"continue\n"}`。
5. 需要取消时调用 `remote_task_cancel`，返回 `status: "cancelling"` 后继续轮询 `remote_task_status` 直到 `status: "cancelled"`。
6. 输出超过 `max_output_size` 时 `truncated=true`。从 `offset=0` 重新读取获取全部保留内容。

SSH 断开或本地服务退出后，重新调用 `ssh_connect`，再使用原 `task_id` 和保存的 `offset` 继续查询和读取，不重新启动任务。

参数限制：

- 同步 Shell 超时上限 `max_shell_timeout_ms`，默认 1 小时；异步任务超时上限 `max_task_timeout_ms`，默认 24 小时；Native Tool 超时上限 `max_tool_timeout_ms`，默认 5 分钟。
- 默认并发上限：任务 16 个，工具与同步 Shell 各 8 个。
- 长时间运行的工作使用 `remote_shell_start`，不长时间阻塞在 `remote_shell`。

## 步骤七：管理主机与 Agent

使用本地管理 REST API。响应信封为 `{request_id, success, data, error, timestamp}`。

```bash
HOST_ID=host-...
# 查看主机状态
curl -sS http://127.0.0.1:8899/api/v1/hosts/$HOST_ID/status
# 查看 Agent 状态
curl -sS http://127.0.0.1:8899/api/v1/hosts/$HOST_ID/agent/status
# 强制安装或升级 Agent，失败时自动回滚
curl -sS -X POST http://127.0.0.1:8899/api/v1/hosts/$HOST_ID/agent/install
# 停止 Agent（SSH 需保持连接）
curl -sS -X POST http://127.0.0.1:8899/api/v1/hosts/$HOST_ID/agent/stop
# 启动 Agent
curl -sS -X POST http://127.0.0.1:8899/api/v1/hosts/$HOST_ID/agent/start
# 断开并删除主机配置、本地凭据与 Token
curl -sS -X DELETE http://127.0.0.1:8899/api/v1/hosts/$HOST_ID
```

更新主机配置使用 `PUT /api/v1/hosts/{id}`，仅在主机断开状态执行；请求体字段与 `ssh_add_host` 的 `host_config` 相同，未提供的字段保持不变。

HTTP 状态码：`200`/`201` 成功，`400` 参数错误，`404` 主机不存在，`409` 主机未 READY，`500` 内部或远程错误。

## 步骤八：停止与清理

停止本地服务（远程 Agent 与运行中的任务继续运行）：

```bash
kill "$(cat ~/.ssh-remote-mcp/ssh-remote-mcp.pid)"
```

```powershell
Stop-Process -Id (Get-Content "$env:USERPROFILE\.ssh-remote-mcp\ssh-remote-mcp.pid")
```

删除主机：调用 `ssh_remove_host` 或执行 `DELETE /api/v1/hosts/{id}`。该操作断开连接并删除本地主机配置、凭据文件和 Token 文件，保留远程 `~/.remote_tool`。

清理远程 Agent：

1. 执行 `POST /api/v1/hosts/{id}/agent/stop` 停止 Agent。
2. 调用 `remote_shell` 执行 `rm -rf ~/.remote_tool`。
3. 调用 `ssh_remove_host` 删除主机配置。

## 错误处理对照表

| 现象或错误码 | 执行动作 |
| --- | --- |
| `ERROR [HOST_NOT_READY]` | 调用 `ssh_connect`，再调用 `ssh_status`；仍失败时调用本地 API `GET /api/v1/hosts/{id}/agent/status` 并查看本地日志。 |
| `ERROR [UNAUTHORIZED]` | 重新调用 `ssh_connect`。不输出 Token 内容。 |
| `ERROR [INVALID_ARGUMENT]` | 按错误文本修正参数：补全必填字段，路径改为绝对路径，修正正则或数值范围。 |
| `ERROR [TOOL_NOT_FOUND]` | 核对 `remote_execute` 的 `tool` 名称，改为 13 个 Native Tool 名称之一。 |
| `ERROR [PERMISSION_DENIED]` | 改用 `allowed_roots` 范围内的路径，或检查远程文件系统权限。 |
| `ERROR [TOOL_EXECUTION_FAILED]` | 按 `message` 调整操作：确认文件存在、目录为 Git 仓库、远程已安装 `git`、目标进程存在。 |
| `ERROR [TASK_NOT_FOUND]` | 核对 `host_id` 与 `task_id`。不猜测任务 ID。 |
| `ERROR [TASK_TIMEOUT]` | 调大 `timeout_ms`（不超过对应上限），或改用 `remote_shell_start` 异步执行。 |
| `ERROR [RESOURCE_LIMIT]` | 等待运行中的任务结束，或调用 `remote_task_cancel` 取消任务，再重试。 |
| `ERROR [INTERNAL_ERROR]`，文本含 `remote agent request failed` | 调用 `ssh_connect` 重建隧道后重试。 |
| `ssh_connect` 报 `unknown host key` 或 `host key mismatch` | 把报错中的 `SHA256:...` 写入 `host_key_fingerprint`，或把正确密钥加入 `known_hosts`，再调用 `ssh_connect`。 |
| `ssh_connect` 报 `unsupported remote architecture` 或缺少 `remote_tool` 二进制 | 把与远程 `uname -m` 匹配的 `remote_tool-linux-amd64` 或 `remote_tool-linux-arm64` 放入 `agent.binaries_dir`。 |
| `agent upgrade failed ... rolled back to previous binary` | 替换 `agent.binaries_dir` 中的二进制，再调用 `ssh_connect` 或 `POST /api/v1/hosts/{id}/agent/install`。 |
| `ssh_connect` 报连接超时或认证失败 | 核对地址、端口、用户名；`password_env` 对应的环境变量需存在于本地服务进程环境中；核对私钥路径与权限。 |
| `credential set` 或 `credential import` 报 `connectivity verification failed` | 核对 `--host`、`--port`、`--username` 与密码；`known_hosts` 无记录或指纹不匹配时补充 `--known-hosts` 或 `--host-key-fingerprint`，再重新执行命令。 |
| `ssh_add_host` 报 `credential "<id>" not found` | 先执行 `ssh-remote-mcp credential set` 或 `credential import` 创建 `<id>`，或修正 `auth_ref`。 |
| `ssh_add_host` 报 `insecure permissions` | 对凭据文件执行 `chmod 600 <credential-file>` 后重试。 |

## 日志与文件位置

| 项目 | Linux | Windows |
| --- | --- | --- |
| 本地服务日志 | `~/.ssh-remote-mcp/logs/ssh-remote-mcp.log` | `%USERPROFILE%\.ssh-remote-mcp\logs\ssh-remote-mcp.log` |
| 后台标准输出 | `~/.ssh-remote-mcp/logs/stdout.log` | `Start-Process` 启动时不生成，需要时重定向 |
| 本地数据库 | `~/.ssh-remote-mcp/data.db` | `%USERPROFILE%\.ssh-remote-mcp\data.db` |
| 凭据目录 | `~/.ssh-remote-mcp/credentials/` | `%USERPROFILE%\.ssh-remote-mcp\credentials\` |
| Token 目录 | `~/.ssh-remote-mcp/tokens/` | `%USERPROFILE%\.ssh-remote-mcp\tokens\` |
| 远程 Agent 日志 | `~/.remote_tool/logs/agent.log` | 同左（位于远程 Linux 主机） |
| 远程任务数据库 | `~/.remote_tool/data/remote_tool.db` | 同左 |
| 远程任务输出 | `~/.remote_tool/data/tasks/<task_id>/stdout.log*`、`stderr.log*` | 同左 |
| 远程 Agent PID | `~/.remote_tool/runtime/agent.pid` | 同左 |

日志和审计记录不写入密码、私钥、Token、环境变量值和完整命令输出。Windows 上凭据与 Token 文件的访问控制由 `%USERPROFILE%` 目录的 Windows ACL 决定。

## 已验证环境与限制

- 已验证：本地 Linux `amd64`、Go 1.26、OpenCode v2.5.1；远程 SSH 目标为 Linux `amd64` 主机。
- 已验证：`opencode mcp add ssh-remote-mcp --url http://127.0.0.1:8899/mcp` 与显式 `oauth: false`、`protocol: "legacy"` 两种配置均显示 `✓ ssh-remote-mcp connected`；`curl` 调用 `initialize` 与 `tools/list` 返回 19 个工具。
- 已验证：`credential set` 在真实主机上完成连通性验证并保存 `0600` 凭据文件，错误密码不写入文件；通过 `auth_ref: "credential:<id>"` 添加主机并连接成功。
- 已构建未运行验证：`linux/arm64`、`windows/amd64`、`windows/arm64` 本地服务；Windows zip 包名为 `dist/ssh-remote-mcp-0.1.0-windows-<arch>.zip`。
- 未实现：WebSocket `/events` 事件流；任务输出通过 HTTP 轮询获取。
- 未验证：多主机真实并发；Windows 主机上的实际运行。
- 已知行为：Agent 重启后接管的任务在进程退出时状态为 `failed`、`exit_code` 为空，重启前的输出仍可读取。
- 本地管理 API 与 MCP 端点无独立鉴权，仅监听 `127.0.0.1`。
