# Codex Feishu Sync

Codex Feishu Sync 是一个可单独安装的 Codex 插件与本地 Go 桥接服务。它为每个 Codex thread 绑定一个飞书群，在 Codex 与飞书之间同步可见消息、运行状态、工具输出和需要人工处理的审批或问题。所有 Codex thread 通过 `thread_id` 独立路由；内部推理不会转发。

## 机器人私聊

[私聊与菜单说明](docs/private.md)介绍新对话、历史会话、会话状态、更多功能和使用帮助。可以直接发文字，新对话使用独立只读工作区，历史会话支持接续同一 App Server 中的 Codex Desktop 和 CLI 会话，沿用原权限。默认不开启，需要单独运行 `codex-duplex -private`。共享会话可单独开启私聊审批，使用前请阅读[权限与审批范围](docs/private.md)。

## Linux 双向联调（第二阶段）

[专用测试群使用说明](docs/duplex.md)介绍如何用 `codex-duplex` 连接已有 App Server。只支持显式绑定一个测试会话与一个私有群，默认前台运行 15 分钟。该入口使用独立的 lark-cli 配置，不需要运行旧版 setup 或安装系统服务。

## Linux 只读验证（第一阶段）

已有 Codex App Server 的机器可单独使用 `codex-observe`。需要 Go 1.24 或更高版本。下文的桥接服务安装步骤会启用其他功能，**只读验证请跳过安装和服务配置**。

```bash
# 列出当前账号索引中的未归档交互会话，输出 JSON Lines
go run ./cmd/codex-observe

# 用上一步选定的测试会话 ID 替换占位符
go run ./cmd/codex-observe -thread '<thread-id>' -duration 30s
```

默认连接 `$CODEX_HOME/app-server-control/app-server-control.sock`，未设置 `CODEX_HOME` 时使用 `~/.codex`。可用 `-socket` 指定路径。目标须为当前用户的私有 Unix Socket，连接时还会校验对端 UID。连接失败或断线即退出，不启动子服务，不自动重连。

只发送初始化握手、`thread/list` 和不带对话历史的 `thread/read`。输出仅包含 ID、来源和状态。来源标签无法判断客户端操作系统。请勿公开真实会话 ID。此命令不连接飞书、不处理审批、不写入桥接队列。

指定 ID 后先输出一次状态，随后只输出变化。收到该会话的 `thread/status/changed` 通知时立即重读，并每 3 秒校正一次。Codex 0.179.0 没有独立的只读订阅接口，此命令不调用 `thread/resume`。若服务端不推送通知，短暂状态可能漏掉。可在另一个客户端操作专用测试会话，核对两端的状态变化。

默认 30 秒后结束，也可按 Ctrl+C。无需卸载或停用服务。以下功能和安装说明仅适用于原有的 `codex-feishu`。

## 功能

- 支持飞书和 Lark，使用官方 Go Channel SDK 建立 WebSocket 长连接。
- 支持 Codex CLI 和可由本机 App Server 列出的 VS Code 会话。
- 新配置默认关闭自动建群，可显式开启为每个 thread 创建私有群，也可手动绑定已有群；群在会话结束后保留。
- 飞书消息发送到对应 thread；忙碌时排队，`/interrupt <指令>` 请求中断当前轮次并优先提交该指令。若当前轮次编号暂不可用，指令仍会优先排队，并在群里明确提示无法立即中断。
- 飞书卡片可通过或拒绝工具审批；Codex 的问题可在对应群里用自由文本回答。
- 同步助手消息、用户消息、计划更新和状态；可配置工具输出范围：`conversation_status`、`with_tools`、`all_visible`；发送时机：`after_turn`、`streaming`。
- 首次绑定时记录当前历史基线，避免把旧对话整段转发；后续服务重启会从 App Server 恢复已完成 turn，只补发本地未记录的条目。App Server 不可见或未保留的会话不在恢复范围内。
- 用户级服务支持 Linux/WSL systemd、macOS launchd 和 Windows Task Scheduler。

## 安装

需要 Codex CLI、Go 1.24 或更新版本，以及一个飞书或 Lark 自建应用。Windows 运行时可直接使用发布文件；从源码构建则需要 Go。

先构建并把 `codex-feishu` 加入 `PATH`。下面以 Linux、macOS 或 WSL 为例：

```bash
mkdir -p "$HOME/.local/bin"
go build -trimpath -o "$HOME/.local/bin/codex-feishu" ./cmd/codex-feishu
export PATH="$HOME/.local/bin:$PATH"
```

Windows 可在 PowerShell 中构建，并把输出目录加入用户 `PATH`：

```powershell
New-Item -ItemType Directory -Force "$env:USERPROFILE\bin" | Out-Null
go build -trimpath -o "$env:USERPROFILE\bin\codex-feishu.exe" .\cmd\codex-feishu
```

将下方 `<owner>/<repo>` 替换为本仓库的 Git 地址：

```bash
codex plugin marketplace add https://github.com/<owner>/<repo>
codex plugin add codex-feishu-sync@codex-feishu-sync
codex-feishu setup
```

`setup` 会交互式检查飞书凭据、保存用户级配置、将可执行文件安装到 Codex CLI 所在目录，并安装和启动当前用户的系统服务。配置所需的应用权限见[飞书应用配置](docs/feishu-app-setup.md)。

安装后可检查服务和本机 thread：

```bash
codex-feishu status
codex-feishu threads
codex-feishu diagnose
```

## 绑定已有群

`codex-feishu threads` 会列出当前 App Server 可见的 thread。将目标 thread 与已有飞书群绑定：

```bash
codex-feishu bind --thread <thread_id> --chat <chat_id>
```

不自动建群时，保留 `setup` 中的自动建群选项为 `no`，之后用此命令绑定。`chat_id` 可从飞书群详情或开发者工具中获取。

## 配置与数据

设置向导会把配置和状态写入当前操作系统的用户配置目录下的 `codex-feishu-sync` 子目录。应用 Secret 单独保存在 `credentials.json`；Unix 系统目录权限为 `0700`，凭据文件权限为 `0600`。Windows 使用当前用户配置目录的访问控制。

本地状态包括 thread 与群的绑定、飞书事件和 Codex 条目去重记录、历史基线、尚未提交的飞书消息队列和服务日志。排队中的飞书消息会暂存为明文 JSON 文件；应按本机 Codex 数据的敏感级别保护用户配置目录。插件 hook 仅暂存 thread/session 标识、工作目录和来源，不保存 prompt。

## 卸载与清理

```bash
codex-feishu uninstall
```

此命令停止并移除用户级服务、移除 Codex 插件并删除安装的桥接程序，保留本地配置、凭据和绑定。确认也要删除本地数据后运行：

```bash
codex-feishu uninstall --purge-data
```

卸载不会移除你主动添加的 marketplace 来源，也不会删除飞书群。升级时先安装新版桥接程序，再运行 `codex-feishu setup`；向导会验证连接并替换旧服务。

对于 Git marketplace，可先刷新来源并重新安装插件，再用新版桥接程序运行 `setup`：

```bash
codex plugin marketplace upgrade codex-feishu-sync
codex plugin remove codex-feishu-sync@codex-feishu-sync
codex plugin add codex-feishu-sync@codex-feishu-sync
codex-feishu setup
```

WSL 使用 Linux 构建文件和 systemd 用户服务；需要在发行版中启用 systemd。运行 `codex-feishu bind` 时，如果桥接服务正在运行，程序会短暂停止服务、写入绑定并重新启动，以加载最新映射。

## 验证范围

运行 `codex-feishu diagnose` 可检查 App Server thread 列表，并尝试在一个 App Server 连接中并发恢复两个历史 CLI thread。恢复补发以 App Server 返回的已完成 turn 与条目 ID 为准；第一次记录某 thread 时只建历史基线，后续重启才补发未见过的完成条目。它不能代替两个同时活动 CLI 任务的实时订阅验收；只有本机同时存在两个活动 CLI thread 时才可检查该场景。VS Code thread 可见性不代表其他 Codex 客户端来源都受支持。

Linux、macOS、Windows 与 WSL 的服务构建由 CI 交叉编译检查。系统服务登录自启仍需在对应操作系统做安装和重启验收。飞书 WebSocket 实际收发、群创建和卡片回调需要在已发布并安装应用的测试租户完成端到端验证。

## 开发

```bash
go test ./...
go build ./cmd/codex-feishu
```

在仓库根目录添加 GitHub tag（例如 `v0.1.0`）会构建 Linux、macOS 和 Windows 发布文件。WSL 使用 Linux 构建文件。

## 许可

本项目使用 MIT License，见 [LICENSE](LICENSE)。

## 相关资料

- [Codex 插件打包](https://developers.openai.com/plugins/build/plugins)
- [Codex App Server](https://learn.chatgpt.com/docs/app-server)
- [飞书机器人概述](https://open.feishu.cn/document/client-docs/bot-v3/bot-overview)
- [Lark Go Channel SDK](https://github.com/larksuite/channel-sdk-go)
