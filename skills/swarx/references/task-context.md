# 让 Pi 或 OpenCode 查阅 agy 的测试结果

在 Antigravity CLI（agy）中输入这条请求。首次使用前，先按下文配置项目和预设。

> /swarx 请在调查前创建任务并开启证据共享。调查测试失败的原因，通过 brief 把计划交给一名 pi-ember-free 成员。你负责验收。模型不可用时告诉我原因，未经同意不要换模型或合入。

使用 OpenCode 时，把预设换成 `opencode-ember-free`。每次只派一个所选成员。测试输出可能包含机密，也可能随工具结果进入模型服务方的上下文。**只在允许共享这些输出的项目中启用。** 无法确认渠道、地区、额度或数据规则时，用合成项目验证。

## 配置一次

在项目根目录的 `.agents/hooks.json` 中合并下列顶层项。保留其他 Hook。按 `command -v swarx` 的结果填写绝对路径，避免依赖 Hook 的工作目录。进入 agy 后用 `/hooks` 确认已加载。[PostToolUse 文本结果](https://antigravity.google/docs/hooks/#posttooluse)需要 agy 1.5.22 或更高版本。

```json
{
  "swarx-evidence": {
    "PostToolUse": [{
      "matcher": "^run_command$",
      "hooks": [{"type": "command", "command": "/absolute/path/to/swarx context ingest", "timeout": 2}]
    }]
  }
}
```

已有匹配的预设就直接用。需要新增时，先用原生客户端确认模型 ID 和账号权限，选择一条命令在项目根目录运行。同名预设会被更新。[Pi](https://docs.pi.dev/latest/providers) 复用已有 OpenRouter 配置。[OpenCode](https://opencode.ai/docs/cli/acp/) 使用自己的 ACP 进程和账号。免费档会变化，使用前分别核对 [OpenRouter 的模型与路由](https://openrouter.ai/meta/muse-ember-1.1:free)和 [OpenCode 的地区、限额及保留条款](https://opencode.ai/docs/console/models/)。

```sh
swarx profiles set --scope repo --id pi-ember-free --agent pi --model openrouter/meta/muse-ember-1.1:free
# 或
swarx profiles set --scope repo --id opencode-ember-free --agent opencode --model opencode/muse-ember-1.1-free
```

用 `swarx models --allow pi-ember-free --refresh` 核对所选预设的目录。换用 OpenCode 时，同步替换命令中的预设名。CLI 已安装、账号已登录和 Swarx 已授权是三项独立条件。目录缺失或选模回读不一致时，成员会在发送提示前停止。

## 在 agy 里开始任务

让 agy 在项目根目录依次执行下列命令。把 `TASK_ID` 换成第一步返回的任务 ID。测试可以失败。若宿主提示无法连接本地套接字，先检查 `swarx doctor --json`，按宿主权限提示批准相应的本地 Swarx 操作。

```sh
swarx --json create --lead-agent agy --title "调查失败时序" --goal "解释失败并验证修复" --allow-profile pi-ember-free
swarx context enable --task TASK_ID
go test ./...
swarx context status --task TASK_ID
swarx spawn --task TASK_ID --name investigator --profile pi-ember-free --brief "核对失败时序，修复后运行相关测试并送验"
```

`collection=true` 表示本轮已绑定。看 `observations` 确认实际收录数。仅支持项目根目录的简单 `go test`、`go test .` 和 `go test ./...`，可在包名前依次加 `-count=1` 和 `-run TestName`。拼接命令、后台启动回执、敏感标记和超过 256 KiB 的输入会跳过。过滤无法识别所有秘密。守护进程信任本机同一用户的进程。成员凭据限制 MCP 访问，无法替代操作系统隔离。独立测试目录可显式加 `--worktree off`，它会直接使用该目录。

成员可用 `worker_search_context` 查询 `{"query":"TestStopBeforeCreate"}`，或用返回的 ID 读取 `{"id":"obs_…","offset":0}`。按字面匹配最近 3 条结果，每条最多 300 个字符。翻页沿用 `next_offset`。未命中时可自行调查。历史输出可能被截断，`head_only` 只记录采集时的 Git HEAD，`unknown` 表示版本未知。签收前仍须核对当前版本。

## 停止与清理

- `swarx context disable --task TASK_ID` 停止采集，保留已有记录。任务结束、移交或守护进程重启也会解除绑定。继续采集需由当前 agy 负责人重新启用。重开后的新一轮看不到旧记录。派工前先启用，已经启动的成员不会自动增加工具。
- `swarx context clear --task TASK_ID` 停止采集并删除该任务所有轮次的 Swarx 证据。Swarx 会停止自动恢复这些轮次的旧会话。已发给模型的内容、在用会话和原生客户端的历史记录仍可能保留。要取消项目接入，移除 `swarx-evidence` 项。
- 每条最多保留 32 KiB，超长保留首尾。每轮最多 256 条或 2 MiB。采集和查询均不发帖、不唤醒成员、不移动消息板游标。计划、澄清、送验和签收继续走消息板。
