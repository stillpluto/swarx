# Swarx 单任务观察页

前台创建、复用或显式重开任务成功后，Swarx 请求打开该任务的只读视图。查看成员的分工、等待对象、消息、失败用例和送验版本。审批、回复、合并仍在原对话中进行。页面关闭或打开失败都不改变任务结果。

## 自动打开

- 支持 [MCP Apps](https://modelcontextprotocol.io/extensions/apps/overview) 的前台可直接渲染内嵌页面。Swarx 根据客户端在初始化时声明的能力提供资源，向 [Antigravity App](https://antigravity.google/docs/mcp-apps/#entrypoints) 请求会话侧栏，向 [Claude Desktop](https://claude.com/docs/connectors/building/mcp-apps/display-modes) 请求在侧栏展开。实际布局由宿主决定，有些宿主会保留聊天内嵌布局。仅声明通用内嵌能力时，Swarx 仍会尝试前台预览或系统浏览器。
- 有内置浏览器的前台可以按 [Swarx 技能](../skills/swarx/SKILL.md) 请求 `panel`，用本次响应里的链接在当前对话旁打开页面。Codex 使用 `open_in_codex`。其他客户端使用各自提供的预览工具。
- 普通终端和不支持上述方式的 MCP 客户端默认调用系统浏览器。自动模式在 CI、SSH 或没有图形会话的 Linux 上仅返回链接。浏览器需要能访问运行守护进程的本机地址。

安装或更新后，重新打开前台客户端以加载技能和 MCP 工具。接入技能和注册 MCP 是两件事。当前 `swarx setup codex` 会注册 MCP，`setup agy` 和 `setup claude` 只链接技能。要在支持 MCP Apps 的其他宿主内使用原生资源，将 `swarx mcp --mode lead` 注册为本地 stdio 服务。

## 选择显示位置

| 模式 | 行为 |
| --- | --- |
| `auto` | 默认。优先采用已协商的宿主视图，普通终端尝试打开浏览器 |
| `panel` | 供有侧栏工具的前台使用。原生侧栏不可用时返回 URL，交给调用者打开 |
| `browser` | 直接尝试打开系统浏览器 |
| `off` | 禁止自动打开，不为本次调用申请链接 |

通过环境变量 `SWARX_VIEW` 配置默认值。`team`、`create`、`reopen`、`mcp` 和 `view` 可用 `--view` 覆盖。以下示例假设 `SWARX_TASK_ID` 已设置。也可用 `--task` 明确指定任务。

```sh
# 重开现有任务的观察页，不改变任务状态
swarx view --view browser

# 仅取得当前任务的本地地址
swarx --json view --view panel

# 在脚本中创建任务，不触发窗口
SWARX_VIEW=off swarx --json create --reuse-task= --title '检查导出' --goal '复核 CSV 格式' --lead-agent codex
```

创建与重开返回值中的 `view.target` 指示本次处理方式。`app` 由宿主渲染，`panel` 由前台工具打开，`browser` 已调用系统启动器，`existing` 表示已有页面正在订阅当前任务，`link` 表示未能自动展示，请检查 `view.warning`。关闭显示时省略 `view`。视图失败时不要重新建任务。

## 数据范围和刷新

守护进程按需监听本机回环地址。每个链接只能访问一个任务，守护进程重启后链接失效。用 `swarx view` 重新取得链接。链接可读取任务内容，请勿转发链接或共享端口。

浏览器订阅单任务事件流，有变化时读取新增消息和成员状态。断流时自动重连并暂用低频轮询。原生 MCP 视图通过仅供应用使用的只读工具刷新，不连接本机端口。页面隐藏时暂停更新。查看页面不会移动成员的已读位置，主题读取仍按原有规则审计。

## 独立开发预览

在仓库根目录执行 `CGO_ENABLED=0 go run ./web -task "$SWARX_TASK_ID"`。使用已有的 `swarxd`，支持 `SWARX_SOCKET`，默认分配临时端口。按 Ctrl+C 停止预览，任务仍会继续。

用 `CGO_ENABLED=0 go run ./web -snapshot ./task.json` 可以查看一份本地静态快照。文件采用观察页首次读取的 JSON 格式，须有 `task.id` 和 `task.title`，可附带 `workers`、`posts` 和 `pending_permissions`。快照模式不连接守护进程。
