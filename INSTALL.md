# 首次接入 Swarx

这份指南供协助用户安装的智能体使用。目标是在用户常用的客户端中接入 Swarx，并确认能查到指定后台成员的模型。安装阶段不派工，不发送测试提示，也不修改项目文件。

## 1. 确认从哪里发起、请谁协作

五端（Antigravity、Codex、Claude Code、Pi、OpenCode）均支持后台执行、`self` 和直接模型扫描。沿用用户已经指定的客户端和分工。只在缺少必要信息时询问，例如“你想在 Codex 里请 Antigravity 帮忙，还是反过来？”不要根据已安装的软件替用户选择模型服务。

| 发起方 | 审查方 | 安装脚本参数 |
| --- | --- | --- |
| Codex | Antigravity | `--connect codex agy` |
| Antigravity CLI | Codex | `--connect agy codex` |
| Claude Code | Codex 或 Antigravity | `--connect claude codex` 或 `--connect claude agy` |

上表是安装脚本的便捷接入组合。其他组合先单独安装 CLI，再按需为 Codex、Antigravity 或 Claude Code 执行 `swarx setup <客户端>`。Pi 和 OpenCode 可用 `swarx team --agent pi` 或 `swarx team --agent opencode` 从终端发起，或在前台客户端自行配置 stdio MCP（`swarx mcp --mode lead --lead-agent pi` 或 `swarx mcp --mode lead --lead-agent opencode`）。安装期间只说明入口，暂不启动团队。

只安装了桌面版也可以从这里开始。向用户说明，Swarx 会启动新的后台会话。接入 Codex 需要 `codex` 命令来注册 MCP。Antigravity 的命令行入口和后台驱动都由 `agy` 提供。

## 2. 预览并说明改动

支持 macOS 和 Linux（glibc），架构为 x86-64 或 ARM64。使用仓库中的 [scripts/install-cli.sh](scripts/install-cli.sh)，或把官方脚本下载到临时文件。以下以 Codex 发起、Antigravity 审查为例。两次调用要使用相同的脚本和分工，跨终端操作时保留临时文件路径。

```sh
installer=$(mktemp) &&
  curl -fsSL https://raw.githubusercontent.com/stillpluto/swarx/main/scripts/install-cli.sh -o "$installer" &&
  sh "$installer" --connect codex agy --dry-run
```

告诉用户会复用哪些程序、缺哪些依赖、将改动哪个客户端。首次安装会在 `~/.local/share/swarx/cli` 存放程序和技能，并创建 `~/.local/bin/swarx`。只为发起方链接技能。Codex 还会注册或复用全局 MCP 服务 `swarx`。

在用户同意的范围内继续。需要额外安装软件、写入尚未授权的配置或使用其他厂商服务时，先说明原因并征得同意。不要让用户在聊天中粘贴凭据。

## 3. 只补缺少的组件

先排除当前终端的 `PATH` 与桌面客户端不同的情况。只安装预览报告中缺失的组件，使用厂商提供的安装方式。

| 缺少的命令 | 如何处理 |
| --- | --- |
| `codex` | 按 [Codex CLI 安装指南](https://developers.openai.com/codex/cli/) 安装。只有 Codex 作为发起方时，接入脚本才检查它。 |
| `agy` | 按 [Antigravity 入门指南](https://antigravity.google/docs/getting-started/) 安装 CLI。优先复用[本机登录状态](https://antigravity.google/docs/install/)。 |
| `codex-acp` | 按 [Codex ACP 安装指南](https://github.com/agentclientprotocol/codex-acp) 安装。已有 npm 时可用 `npm install -g @agentclientprotocol/codex-acp`。只有 `npx` 时，Swarx 无法查询 Codex 模型。 |
| `claude-code-acp` | Claude Code 后台所需的 ACP 驱动。核对用户的 Claude 登录状态和本机驱动。 |
| `pi`、`opencode` | 仅当用户指定这些客户端时，按对应客户端的安装指南补齐命令并确认登录。 |

补齐后去掉 `--dry-run`。脚本会复用找到的 Swarx，否则安装并校验最新稳定版。若接入失败，保留现有配置，按提示解决冲突后重试。不要覆盖同名技能或 MCP 服务。

```sh
sh "$installer" --connect codex agy
```

如果安装脚本提示 `PATH` 中没有新程序，在当前终端执行 `export PATH="$HOME/.local/bin:$PATH"`。确认 `command -v swarx` 指向预期版本。不要擅自改写用户的 shell 启动文件。

## 4. 验证后回到原对话

在用户选定的项目目录运行 `swarx doctor --json`，核对程序版本和驱动路径。当前开发版使用 v2 协议及独立的 `state-v2.db`。更新前先完成旧版任务并停止旧 daemon，保留原 `state.db`。守护进程首次运行前可以处于停止状态。不要把诊断全文贴到对话中。

在用户允许连接相应服务后运行 `swarx models --refresh`。该命令会向项目中所有符合预设限制的驱动查询模型，默认五端均可参与扫描，不发送任务提示。项目或任务有预设白名单时，仍遵循其限制。如果可扫描的范围超出用户授权，停在环境检查，说明哪些连接尚未验证，先由用户明确授权扫描范围。

- 目标成员对应的 `Models for <客户端>` 下列出模型，才算完成模型查询。进程退出码为 0 也可能包含单个驱动的错误。
- 若需要登录，让用户通过官方客户端完成登录，再刷新模型列表。Antigravity 支持 [`agy acp --login`](https://antigravity.google/docs/cli/acp/)。若找不到驱动，核对守护进程看到的路径和项目授权，不要反复安装或中断在途任务。
- 报告已接入的客户端、已验证的后台成员和仍需处理的问题。删除本次下载的临时脚本。提示用户重新打开客户端，在新对话中使用安装脚本给出的只读审查请求。若用户已有任务，保留原要求，避免让用户重新描述。
