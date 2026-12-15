# 五个客户端怎样共享调查证据

2026-12-15 · macOS arm64 · [项目接入与命令](../skills/swarx/references/task-context.md) · [自动复验](#自动复验)

**五个客户端都在合成项目中完成了前台采集，也分别作为后台成员查回了随机诊断。** 只验证了下表中的组合。最影响体验的限制是宿主交出的文本可能已经截断。查长日志前先看 `swarx context status` 的预览数。

## 最短路径

先在项目根目录运行 `swarx context hook --host agy --install`，再打开 agy。其他客户端把 `agy` 和 `--lead-agent` 一起换成表里的宿主名。安装前可以去掉 `--install` 预览，移除用 `--remove`。仓库的 `swarx setup` 与项目钩子分开管理。

在同一前台会话里，分别调用下面的命令。用实际 ID 替换 `TASK`，用一个已授权预设替换 `PROFILE`。创建和开启要通过同一宿主的 Shell 工具完成。

```sh
swarx create --lead-agent agy --title "取消顺序" --goal "找出取消先于创建的原因并验证修复"
swarx context enable --task TASK --scope tools
# 正常读文件、搜索项目、运行命令
swarx context status --task TASK
swarx context disable --task TASK
swarx spawn --task TASK --name reader --profile PROFILE --brief "解释为什么取消先于创建，给出观察到的顺序。"
```

未启用时不采集。省略 `--scope tools` 只兼容 agy 的有限 Go 测试共享。MCP 来源需在启用时逐个追加 `--mcp SERVER`。宿主把多个含下划线的名字拼在一起时，用 `--mcp lab/get_report` 指定完整名称。读者能看到同轮后续共享的材料，已有成员如果启动时没拿到检索工具，需要启动新成员。

成员可使用 `worker_search_context`。没有线索时传 `{"recent":3}`，有关键字时传 `{"query":"E1047"}`。下一批使用返回的 `next_skip` 作为 `skip`。展开长记录时同时使用命中返回的 `id` 和 `offset`，继续阅读用 `next_offset`。搜索按字面匹配，不重跑命令。工作结束后用 `swarx context clear --task TASK` 停采并清理该任务所有轮次和对应的会话恢复引用。

## 实机结果

每个前台客户端都执行了合成项目的命令，产生一次性随机字符串。核对 SQLite 中的原文、来源及轮次。每个后台客户端都经 `swarx spawn` 启动，实际调用检索工具并报告指定的 8 位字符，逐一与原文比对。前台和后台两列各自描述一次实测，没有遍历全部 25 个组合。

| 宿主和版本 | 前台结果来源 | 后台成员的实测路径 |
| --- | --- | --- |
| `agy` 1.5.30 | [PostToolUse](https://antigravity.google/docs/hooks/)，原生命令、读文件、直接和懒加载 MCP | `agy acp --stdio` 查回 Pi 证据。用 `gemini-4-neon` 和单独的 `low` 档位 |
| `codex` 0.177.4 | [项目 Hook](https://developers.openai.com/codex/hooks/)，Bash 输出，包括 `cat` 读文件 | `codex-acp`，新成员用 `gpt-6.2-sol` 查回另一会话的记录 |
| `opencode` 1.19.6 | 项目插件 `tool.execute.after`，`shell.env` 关联会话。验证 `read`、`bash` 及退出码 | `opencode acp` 用 `opencode/deepseek-v4.1-flash-free` 查回 Claude Code 和 agy 证据 |
| `pi` 1.10.0 | [tool_result](https://docs.pi.dev/latest/extensions#tool_result) 文本块，实测显式加载项目扩展，使用原生会话 ID | `pi --mode rpc` 用 `openrouter/meta/muse-ember-1.1:free` 查回 OpenCode 和 agy 证据 |
| `claude` 2.1.309 | `dspool claude` 和 [项目 Hook](https://code.claude.com/docs/en/hooks)，结构化 Read、Bash | `claude-code-acp` 包装器调用同一个 dspool 通道，查回 agy 证据。无需 Claude 订阅的实测依赖已配置的 DeepSeek 服务 |

**盲测。** agy 在一次独立调用中运行随机命名的程序。程序只运行一次，输出 24 位随机十六进制诊断。关闭采集、确认当前任务只有一条记录、删除程序，再转交测试负责人。Pi 和 OpenCode 在两次明确派工中分别返回了末 8 位和前 8 位。二者在回答前都调用了检索。首次 Pi 回报正确后上游返回 429，导致该轮失败。重启隔离 daemon 后，另一个 Pi 成员用相同免费模型找回此前未公布的中间 8 位，正常结束。任务要求只允许用证据和协作工具，没有把查询词、调用 ID、正文或偏移给模型。这验证了受约束任务里的主动查找，普通开发中自主选择检索的频率尚未测量。

**耗时。** 在带 Git 目录的合成项目里，各投递 32 次 1 KiB 命令结果。计时包括启动 CLI、读取 stdin、与本地 daemon 通信及返回。开启采集时中位数 16.3 ms，P95 为 28.4 ms，32 条均存入。停采时中位数 7.5 ms，P95 为 8.4 ms，记录数不变。该样本不包含模型网络延迟，不能据此推断节省的 Token 数或与单 Agent 的性能差距。

## 使用条件

- **宿主审批。** shell 需要能连接本地 Unix socket。Codex 默认的无网络沙箱和 agy 自动沙箱在本机曾拦截连接。合成实测仅在单次进程允许本地通信，未改全局设置。Codex 使用隔离的测试目录和预审的临时 Hook，日常通过 `/hooks` 确认信任。agy 的默认编排模型在部分无交互试验中请求退出计划模式，最终用明确的 Gemini 4 Neon 低档完成。ACP 模型 ID 和 CLI 带档位的模型名可能不同。
- **OpenCode。** 本机设置了 HTTP 代理。1.19.6 的 [ACP 入口](https://github.com/anomalyco/opencode/blob/v1.19.6/packages/opencode/src/cli/cmd/acp.ts#L17-L27) 会连接自己的 HTTP 服务。修复前 `initialize` 成功，`session/new` 约 35–65 秒后报 `-32603`、`service=directory`。只在子进程为 `127.0.0.1` 补齐代理例外，复测约 0.3 秒完成会话创建。未验证桌面 2.x 插件接口。
- **Claude Code。** 前台直接用 `dspool claude`。后台需显式 Claude 预设和可执行的 `claude-code-acp`。本机 CLI 2.1.309 通过了 [适配器](https://github.com/agentclientprotocol/claude-agent-acp) 0.97.0 的实际派工。新版适配器对自定义 Claude 可执行文件有更高版本要求。下方脚本仅在显式运行时安装独立的兼容版本，不会修改默认 PATH、客户端设置或模型。它要求 dspool 已经运行。只在需要该通道的 daemon 启动环境里使用此 PATH。

```sh
# 在 Swarx 仓库执行一次。已有同版本目录时可跳过。
./scripts/install-claude-dspool.sh
dspool status
PATH="$HOME/.local/share/swarx/adapters/claude-dspool-0.97.0/bin:$PATH" swarx daemon
# 在另一终端进入获准项目，按需建立预设
swarx profiles set --scope repo --id claude-ds --agent claude
```

## C01–C10 验收范围

借鉴 Context Mode 的[按需检索与片段展开](https://github.com/mksglu/context-mode/blob/c2cc3fafe45cf28cd3cbe707b96c59efe148126e/src/core/tools/search.ts#L314-L425)和[原生事件处理](https://github.com/mksglu/context-mode/blob/c2cc3fafe45cf28cd3cbe707b96c59efe148126e/src/core/hooks/dispatch.ts#L454-L530)。Swarx 保留宿主执行与审批，按任务使用 SQLite，不要求安装 Context Mode，不替换模型看到的结果。

| 组 | 能取回的材料 | 实测依据与边界 |
| --- | --- | --- |
| C01 通用程序 | 自动收取可见的 Shell 结果，程序名可查 | 五端实机。随机 CLI 不需注册。重定向文件需另读或导入 |
| C02 构建测试 | 成功、失败及编译文本，能确定时记录退出码 | agy 实机非零退出。Go 参数换序及其他构建命令用夹具覆盖 |
| C03 文件和目录 | 自动收取读到的片段，保留相对路径和可识别的范围 | 四端原生文件实机，Codex 通过 Bash。行号及字节偏移有夹具 |
| C04 Git 和诊断 | 查找返回的 diff、日志和 JSON 文本 | 合成回放，未连实际集群和业务数据库 |
| C05 多语言 | 仅收取运行时打印的结果 | 合成脚本与夹具，不附输入文件或脚本参数 |
| C06 网页 | 区分检索摘要和已取得的正文，可导入获准网页文本 | 夹具。未实测联网搜索。不跟链、不自动抓 URL |
| C07 批量和后台 | 独立调用分别入库，合并输出按原样保留 | 实机 agy 延迟约 29 秒后在原调用交付完成文本。按启动 ID 匹配 `manage_task status` 仅夹具验证。未提供可靠终态或可分来源时只能保留可见部分 |
| C08 显式导入 | 文件、目录、stdin、带网址标签的已获正文 | 本地文件系统与 daemon 测试，覆盖同名路径、重复导入、忽略项及越界 |
| C09 MCP | 获准服务器的文本结果，写操作仅提取可解析诊断 | agy 两类调用实机。资源列举和读取只通过夹具，实机无交互尝试未取到资源正文 |
| C10 大结果 | 完整结果可搜中段，预览只搜可见部分 | 6 份 1 MiB 合成正文经 CLI、HTTP 和 SQLite 逐字核对。agy 实机 300,053 字节日志只留下 9,913 字节预览，首尾存在，中段缺失 |

**补全大日志。** 在开启共享期间，对已获准且确实存在的项目文件用 `swarx context import --task TASK --path ./report.log`。Swarx 不会自行读取预览中的文件链接。若宿主已丢弃中段且没有保存原件，无法恢复。每轮最多 256 条、8 MiB，完整单条上限 1 MiB，每次搜索最多返回 3 条短片段。

**边界。** 只在任务允许的材料上使用。过滤无法识别所有秘密。宿主可能在该 Hook 之前或之后替换工具结果。agy 有启用步和根会话校验，其他四端按原生会话和送达时的有效绑定归属。已经排队的旧绑定请求会被拒绝。若宿主缺少启动步或子会话标识，换绑前应先等未完成的工具结束。清理无法撤回已进入模型对话或服务方的副本。

## 自动复验

```sh
CGO_ENABLED=0 go test -count=1 ./internal/evidence ./internal/store ./internal/daemon ./cmd/swarx -run 'Context|ToolsCoverage|HostTool|WalkImport'
CGO_ENABLED=0 go test -count=1 ./tests/e2e -run '^TestE2EContext'
```

[跨客户端测试](../tests/e2e/context_e2e_test.go)用真实 CLI、daemon、SQLite 和 Worker MCP，配合合成 agy 事件及 Pi、OpenCode 协议夹具。两条路径先按来源查找，再用固定前缀查正文，通过返回的 ID 和字符偏移展开。查询期间独立核对 Board 序号和各成员游标。实机验证与该自动测试分别记录。
