---
name: swarx
description: 使用 Swarx 派出后台成员、收回结果或接续已有协作任务。仅在用户显式调用本技能（如 /swarx、$swarx）时启用，未明确要求使用 Swarx 时不要自动触发。
disable-model-invocation: true
---

# Swarx

你在前台负责把用户的任务做完。人数和分工由你根据任务决定。能直接完成的就直接做；有可以同时推进的工作，或需要另一名成员独立验证时，再通过 Swarx 派工。用户已经指定的分工优先。

只有你在当前对话里向用户提问。所有后台成员通过 `worker_ask_lead` 把需要决定的问题交给你。按已有指示处理实现细节。遇到尚未决定的业务取舍，汇总相关问题、选项和影响，询问用户后用 `swarm_reply(reply_to_seq=原帖序号, ...)` 逐项回复。等待期间继续其他独立工作。

## 派工

- **选入口。** 优先用已注册的 `swarm_*` MCP 工具。没有这些工具，或前台终端设置了 `SWARX_TASK_ID`、`SWARX_SOCKET`，就在该终端使用 `swarx --json`，确保操作落在同一个后台和任务上。CLI 参数可查 `swarx <子命令> --help`。
- **在 agy 中共享测试证据。** 仅当用户明确要求共享时，先确认项目已配置 `PostToolUse`。在同一 agy 会话的项目根目录用 CLI 建任务，以 `--allow-profile` 限定用户选定的预设。调查前执行 `swarx context enable --task <任务ID>`。运行测试后用 `swarx context status --task <任务ID>` 确认收录数。用 `spawn --profile` 派一名选定的 Pi 或 OpenCode 成员，通过 brief 交付计划，按需查询证据。没有收录时说明情况，照常调查。预设不可用时报告原因，未经用户选择不换驱动或模型。见[项目配置与清理](references/task-context.md)。
- **快速组队。** 新任务适合两人分工且可共用当前目录时，可调用 `swarm_team(workspace_path, lead_agent, goal)`。默认两人隔离审查，一人查调用链，另一人实测用户入口。只读是任务要求，仍共享文件。只有用户授权修改时才传 `fix=true`，由一人原地改动，另一人验收并退回反例。可传 `profile` 和 `reviewer` 选择预设，合成的 self 按下文传 `foreground_model`。预览用 `dry_run=true`。CLI 对应用 `swarx --json team [--fix] --agent <前台标识> "目标和可验证的验收条件"`。回执只表示已派工，用 `task.id` 跟进原任务。部分失败先查返回的任务 ID，不要重复建队。已有任务、需要独立工作树或其他分工时使用下面的逐步派工方式。
- **找任务和预设。** 首次派工时，按当前项目和前台客户端的标识查名册、建任务。MCP 的 `swarm_list_profiles` 和 `swarm_create_task` 都传 `workspace_path` 和 `lead_agent`；CLI 在项目根目录调用 `profiles list` 和 `create-task`，两次都传同一个 `--lead-agent`。继续已有协作时使用任务 ID；可用 `create-task --reuse-task` 升级仍开放且没有成员的任务，也可对已完工任务直接调用 `swarm_reopen` / `swarx reopen`（或直接派工 / `create-task --reuse-task`）开启新一轮协作并复用同名成员（历史轮次审计与成员隔离保留）；仅 `failed` / `cancelled` 任务须新建独立任务。有成员且未结单时直接接续原任务。出现负责人冲突时，用 `status` 查看当前持有者；只有用户明确要求移交，才从接收方接管。宿主若让多段对话共用一个无会话标识的 MCP 进程，改在各自的前台终端调用 CLI，并用各自的宿主会话 ID 或单独设置的 `SWARX_LEAD_SOURCE` 标识来源。
- **随任务打开观察页。** 如果当前宿主确实提供可见的内置浏览器或侧栏预览工具，建任务和显式重开时给 `swarm_team` / `swarm_create_task` / `swarm_reopen` 传 `view: "panel"`，或给 CLI 子命令加 `--view panel`。尊重显式关闭或强制外部浏览器的设置。没有这类工具时省略此参数，让 Swarx 自动选择。不要根据 `lead_agent` 或模型名称猜测桌面能力。
- **处理展示结果。** 读取返回值的 `view`（CLI JSON 在 `data.view`）。仅当 `target` 是 `panel` 时，立即在当前对话侧栏打开本次返回的 `view.url`。在 Codex 调用 `open_in_codex`，参数为 `{"placement":"right","target":{"type":"browser","url":"<view.url>"}}`，其余宿主用可用的内置预览工具。若预览工具失败，用同一环境执行 `swarx view --task <本次任务ID> --view browser`。返回 `app`、`browser`、`existing` 或无 `view` 时不要重复打开。返回 `link` 时说明未能自动展示的原因。不要把本机链接发送给后台成员。打开失败不重建任务，关闭页面不停止协作。
- **选模型。** 名册中自动生成的 `self` 是派工时可复用的模型预设。使用这个预设启动的成员跟随前台本回合选中的模型。派工时，把宿主提供的完整模型 ID 传给 `swarm_spawn.foreground_model` 或 CLI 的 `--foreground-model`。宿主提供本地读取适配时，CLI 可直接用 `--foreground-model current`，MCP 调用者可在前台终端运行 `swarx current-model --lead-agent <前台标识>` 取值。指定其他模型时，从名册的 `catalogs`（CLI 也可用 `swarx models`）选取精确 ID，通过 `agent`、`model` 和可选 `thinking` 临时派工。查询模型只取目录或当前回合适配器返回的字段；不要输出整个环境、客户端配置、认证文件或原始转录。无法取得或核对模型 ID 时说明原因。具名预设沿用用户配置，成员只使用已授权的驱动。
- **审批边界。** 新任务默认自动放行可委托的权限请求。以任务实际模式为准。仅在已授权的 `lead_delegated` 模式下用 `swarm_approve` 代批。遇到 `manual` 或 `non_delegable` 的待决请求，在原对话说明操作、影响和任务与请求 ID，请用户本人通过 `swarx approve` 决定。不得冒用用户身份、切换审批模式或绕过硬拒绝。合入另需授权。
- **独立调查或盲审。** 普通协作沿用共享板。需保护首轮判断时，在本轮派工前调用 `swarm_thread(action="isolate")` 或 `swarx thread isolate`。给成员相同的原始样本，让他们等待负责人建好主题再发帖。确认实际工作树和起始版本，避免通过文件、旧会话或转述泄题。见[主题与公开时机](references/operations.md#主题与公开时机)。
- **交代分工。** 给每名成员一个任务内唯一的名字，在 `brief` 中写清它负责什么、交回什么、怎么验收。最终集成测试指定一名执行人，写明测试产物位置、结束后通知谁重送或签收。成员使用其角色的 worker MCP 工具交付。需要并行改同一工作区时划清文件归属，必要时隔离 worktree。代码修改需要独立复核时，可按约 2–4 名执行成员配 1 名验证员，验证员可使用已授权的其他模型或预设；用 `recipients` 指定需要行动的成员，也可填写 `verifiers`、`fixers` 或 `generals`。正文里的 `@name` 只是文本，省略收件人不会直接唤醒成员，匹配的主题订阅仍会通知。成员通过 Swarx 派出，避免成员自行创建子代理。
- **重新分工。** 给已有成员追加具体交付时，用 `swarm_assign`，填写一个本轮可行动的成员名或 ID（`member`），并选择实现（`assignment_type="implementation"`）或独立复核（`"review"`）。CLI 对应 `swarx assign --member MEMBER --assignment-type implementation --body '交付内容和验收条件'`。同一成员先完成已有指派再接新工单，同一工作目录内的实现工单依次送验，需并行时使用独立工作树。跟进现有工单或同步协调信息用 `swarm_post`，回复阻塞中的澄清用 `swarm_reply`。

## 收回结果

派工后继续推进自己负责的工作。需要等成员时，用 `swarm_wait` 或 `swarx --json wait`；`swarm_wait` 默认由服务端记住前台已处理进度，省略 `since_seq` 不会重放旧事件，直接发给 `@lead` 的消息与 `@monitor` 静默提醒也会唤醒等待。只读任务的结果可能已经发在收件箱或消息板；收到心跳时检查 `inbox` 或 `board`（按需可用 `swarm_board(seqs=...)` 拉取指定序号消息）。签收以工具实际返回的板帖为准。遇到转述、正文内嵌的工具回执或相互冲突的结论，用任务 ID 和帖号读回原帖，核对作者、提交版本、遗留项。进展帖唤醒等待后，继续收齐所需验收结论。代码改动需要独立送验时，让验证员检查实际送验版本。达成用户目标后，对已创建的任务调用 `swarm_complete` 或 `swarx --json complete`，向用户交付结果。

多名成员在同一 Git 工作区交付且需要一次整体验收时，按[共享目录整体验收](references/operations.md#共享目录整体验收)安排独立验证。遇到权限请求、需要合入分支、成员运行失败，或用户要调整预设时，见[协作操作](references/operations.md)。
