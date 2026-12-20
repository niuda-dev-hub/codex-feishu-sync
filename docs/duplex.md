# Linux 单群双向联调

仅限专用测试群与测试会话。飞书文本会以该会话现有的权限运行，可能执行工具。应使用隔离工作区，避免把生产凭据或敏感对话放进测试会话。桥接不会自动脱敏。群成员校验与实际发送之间仍有时间差，群历史也可能被后来加入的人看到。

## 准备

- 在 Linux 上准备 Go 1.24+、已运行的 Codex App Server 和独立的飞书自建机器人。已测试 Codex 0.179.0 与 lark-cli 1.0.100。
- 用 `lark-cli config init --new --name codex-test` 建立独立配置。保管好 CLI 的凭据，不要复制 App Secret 到仓库或命令行。
- 启用机器人与长连接事件 `im.message.receive_v1`。核对群内 @ 消息接收、以机器人发送消息和读取群成员的权限。通过 `lark-cli --profile codex-test event consume im.message.receive_v1 --as bot --timeout 30s --dry-run` 检查订阅。
- 手动建立只有自己和该机器人的私有群。用下方命令获取机器人视角下的用户 Open ID 和机器人 App ID。不同应用下的 Open ID 可能不同。
- 在 Desktop 打开专用测试会话并保持空闲。用只读命令定位 ID。请先确认没有遗留的后台命令。

```bash
lark-cli --profile codex-test im +chat-members-list --as bot --chat-id '<oc_群ID>' --page-all
go run ./cmd/codex-observe
go run ./cmd/codex-duplex -profile codex-test -app '<cli_应用ID>' \
  -owner '<ou_用户ID>' -chat '<oc_群ID>' -thread '<测试会话ID>' -duration 15m
```

默认使用 `$CODEX_HOME/app-server-control/app-server-control.sock`，未设置时从 `~/.codex` 读取，也可用 `-socket` 覆盖。只连接本用户的私有 Unix Socket。不会启动独立 App Server、自动建群、处理审批或调用中断接口。

## 联调

看到 App Server 连接成功与飞书事件就绪后，在群里用 @ 菜单选中机器人，再输入 `/codex 只回复 LIVE_OK，不执行命令，不修改文件。`。支持文本及飞书 CLI 转换的富文本。只接受绑定群内指定用户的消息，普通聊天、卡片、其他发送者和斜杠控制命令均忽略。

首次绑定记录已有轮次作为基线。之后按轮次结束同步可见的用户文本、助手回复及状态，不回显已确认的飞书输入，不转发工具输出、推理或进度消息。按状态事件刷新，每 5 秒校正，App Server 断线后按 1 至 30 秒退避重连。会话未加载时请在 Desktop 打开。飞书事件子进程退出会结束联调，检查后重新启动。**再次启动会补发基线之后尚未同步的会话轮次，包括桥接离线期间的内容**。请勿将测试会话改作私人用途。

## 队列与人工核对

前台进程退出后，在相同的启动命令末尾加 `-status` 查看本地队列与确认状态，不连接飞书或 Codex。

- 已入队的消息按 message_id 去重。空闲时按顺序提交，等待相应轮次结束后才继续。提交前写入待确认标记。网络错误或崩溃会保留标记，不自动重复执行。
- 若日志提示结果未知，先检查对应会话。核实后在原命令追加 `-discard-uncertain <消息ID>`，只移除该队首记录并保留去重标记。确需重做时再发送新消息。
- 遇到中断会暂停提交。核实底层命令已经结束后，追加 `-ack-interrupt <中断轮次ID>`。会话空闲无法证明命令已退出。
- 飞书事件到达本地落盘前仍可能丢失。可用 `-recover-message <om_消息ID>` 明确补录单条漏收消息，需要机器人能读取该条消息。此操作读取当前版本的内容，先核对编辑记录。出站重试使用稳定幂等键，平台去重窗口之外仍可能重复。
- 本机仅允许一个写入者及一组固定绑定。状态位于用户配置目录的 `codex-feishu-sync/duplex`，快照用 AES-GCM 加密，随机密钥在同一私有目录的独立文件。无法防护同一系统账号被控制或整个目录泄露。旧版桥接的状态和明文队列不会导入。

## 停止与清理

按 Ctrl+C 或等待时限结束。退出不会主动终止已提交的任务。用 `lark-cli --profile codex-test event status --json` 复查。仅在专用总线无其他使用者时才用 `lark-cli --profile codex-test event stop`，不要强制关闭共享总线。

该入口没有自启动配置。回滚时直接停用并使用只读观察器。更换绑定或永久退出前，先核对所有排队及待确认消息，停机后将整个专用状态目录连同密钥一起移至受保护的归档位置。确认不再需要时清理归档、撤销机器人授权并解散专用群。
