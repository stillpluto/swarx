# Swarx 隐式状态机分析报告

**分析基线**　`main@ce935b0` · 2026-12-25 · 范围覆盖 CLI、MCP、守护进程、SQLite、驱动、Git 工作树、观察页和安装发布流程。

## 结论

Swarx 有 **32 组状态转换规则**。最需要先处理的边界是成员能否继续执行、一次裁决应通知谁、旧消息还能否作为工作投递。四个场景已在 Go 协调器与临时 SQLite 上复现，每个场景重复 10 次均观察到相同问题。

| 编号 | 优先级 | 触发条件 | 可观察后果 |
| --- | --- | --- | --- |
| F1 | 高 | 同一作者的两份交付并发判败，恰好达到返工上限 | 任务等待负责人确认，负责人却只收到超时心跳，作者继续收到返工指令 |
| F2 | 高 | 成员提问后被停止，问题尚未答复时收到定向进度 | 显式重试被拒绝，自动恢复却启动了新一轮模型调用 |
| F3 | 中 | 验证员还没处理送验消息，作者收到修订并重交 | 已失效的旧交付和整体验收指令仍排在新交付前面 |
| F4 | 中 | 负责人把待验交付改派给另一名验证员 | 状态查询与静默提醒各自指向不同的验证员 |

优先级按影响判断。F1、F2 会改变谁能继续行动，F3、F4 可能造成重复检查和等待。现有裁决校验仍能拒绝已失效的交付。本文仅记录现状与修复建议，四项问题均未修复。

## 一、如何理解状态

本文把**需要结合历史、多个字段、计时器或外部资源，才能判断下一步动作**的规则视为隐式状态机。即使已有状态枚举，只要转换条件仍分散在多个调用点，也纳入分析。按业务职责归为 32 组，其中第 28 至 32 组包含多个子流程。单次输入校验、纯格式转换、第三方库和测试替身不单独计数。

| 状态依据 | 代表数据 | 守护进程重启后 |
| --- | --- | --- |
| SQLite 业务记录 | 任务轮次、成员、指派、最新交付、裁决、暂停合入记录 | 保留。开放轮中原为 `starting`、`running`、`idle` 的成员改为 `stopped` |
| SQLite 消息与游标 | 修订编号、问题与回复、已读和已处理序号、负责人领取位置 | 保留。结合当前业务记录重算哪些通知仍有效 |
| 进程内对象 | Runner、授权、会话池、唤醒信号、监控去重、SSE 缓冲 | 随进程结束。重试重新核对授权，按条件恢复原生会话或补充上下文 |
| 外部资源 | 实际分支、提交、工作树文件、原生会话、安装目录 | 独立变化。需要在使用或移除前重新核对 |

成员相关操作需要核对 `task_id + round + worker_id`。同名成员跨轮不继承身份。消息 `seq` 在同一任务内持续递增，指派、交付和裁决各自引用对应的消息编号。重开会切换轮次，恢复归档则保留原轮次。参见[协议定义](../internal/protocol/enums.go#L13)、[存储结构](../internal/store/migrations.go#L18)和[重启处理](../internal/store/entities.go#L605)。

```mermaid
flowchart LR
    T["任务与轮次"] --> W["成员与会话"]
    T --> A["编号指派"]
    A --> D["当前交付"]
    D --> V["单项或整体验收"]
    V -->|失败| R["作者返工计数"]
    R -->|未到上限| W
    R -->|达到上限| L["负责人待办"]
    V -->|通过| G["已验版本"]
    G --> M["合入检查"]
    G --> C["结单检查"]
    D -->|允许免验| C
    W -->|提问| Q["未答问题"]
    Q --> L
    Q -->|阻塞| C
    M -->|暂停| L
    A --> P["写入占用"]
    W --> P
    D --> P
```

图中的箭头表示判断依赖。合入和结单各有入口，任务可以先完成、再尝试合入。只读查询使用已记录的版本，实际操作还会重新检查 Git。

## 二、四个已复现的问题

### F1　并发裁决使升级通知与返工计数不一致

**复现过程**　给同一作者配对验证员，返工上限保持默认值 3。先判败一次，再让作者重交并提交第二张实现指派。对两份有效交付分别调用 `Verdict(fail)`。在测试替身的 `VerifyAnchor` 处等待两个调用都到达，再同时放行。这样两次请求都已读取同一份成员计数，写入仍按生产代码串行执行。

| 最终一笔判败的结果 | 串行对照 | 两次请求交错 |
| --- | --- | --- |
| 数据库返工计数 | 3 | 3 |
| 裁决帖中的 `rework_count` | 3 | 2 |
| `escalated` 与收件人 | `true`，负责人 | `false`，作者 |
| 任务状态 | `waiting_confirmation` | `waiting_confirmation` |
| 负责人未读数与 `wait` | 1，`rework_escalated` | 0，`heartbeat` |

[协调器读取成员](../internal/swarm/delivery.go#L214)后，先[预估次数和收件人](../internal/swarm/delivery.go#L256)，到[写裁决前](../internal/swarm/delivery.go#L294)才获取 `mergeMu`。[存储层](../internal/store/delivery.go#L383)使用数据库当时的值递增计数，并据此更新任务状态。两次写入都成功，但第二条消息仍带着旧预测。

**验收条件**　在一个 SQLite 写事务内，按去重后的作者读取计数、判定是否升级、生成消息并更新状态。对同一初值并发判败，达到上限的那次必须通知负责人，帖中计数须与该次提交的实际计数一致。整体验收覆盖同一作者多份交付时只累计一次。

### F2　未答问题能阻止显式重试，却未阻止自动恢复

**复现过程**　让成员结束首轮执行，调用 `AskLead` 留下一个问题，再调用 `StopWorker`。此时 `RetryWorker` 返回 `conflict`。随后负责人只发一条定向 `progress`，没有发送 `reply`。测试会话收到了包含这条消息的新 `Prompt`。该回合结束后，成员为 `idle`，未答问题仍有 1 条，任务阶段为 `waiting_confirmation`。

[显式重试](../internal/swarm/workers.go#L126)检查 `HasQuestion`。[定向唤醒](../internal/swarm/workers.go#L721)允许恢复已停止成员，[自动恢复入口](../internal/swarm/workers.go#L759)直接进入会话恢复，而 [Runner 循环](../internal/swarm/workers.go#L515)只在非首轮检查未答问题。停止成员保留了问题，但改变了后续消息走的路径。

**验收条件**　所有恢复入口都应遵守同一条规则。只要本轮该成员仍有未答问题，就保留消息并推迟新的模型调用。显式重试、定向进度、广播和部分答复都要覆盖。最后一条答复到达后，待处理消息应按序送达一次。

### F3　修订已经撤销验收资格，旧工作仍能进入队列

**复现过程**　验证员只处理过初始指派 #1。作者收到指派 #2，提交 #3。负责人下发覆盖 #3 的整体验收 #4，随后以 #5 修订作者的指派 #2。作者按最新修订提交 #6。

| 检查点 | 观察结果 |
| --- | --- |
| 旧交付 #3 与整体验收 #4 | 两条记录均为 `superseded` |
| 验证员未处理队列 | 依次返回 #3、#4、#6 |
| 对旧交付 #3 发出通过裁决 | 返回 `conflict` |

[修订事务](../internal/store/delivery.go#L129)会使旧交付及其待处理整体验收失效。[成员队列查询](../internal/store/board.go#L244)排除了已弃用指派及其修订，但仍能选中失效的送验帖和整体验收帖。[Runner](../internal/swarm/workers.go#L531)从这条队列构建下一轮输入。本次直接验证到了队列和裁决层，未测量真实模型在旧工作上消耗的时间或额度。

**验收条件**　保持历史读板和按编号回查的可见性。在自动投递时，根据当前指派、最新交付和有效验收关系筛选消息。上述例子中应仅自动投递 #6，同时保留夹在新旧交付之间仍有效的普通消息。

### F4　整体验收改派后，监控仍提醒原验证员

**复现过程**　在共享消息轮中，将作者配对给 `qa`。送验后，另派 `newcheck` 对该交付进行整体验收。关闭后台定时循环，将监控阈值设为一分钟，用一小时后的时间调用 `checkIdleTask`。当前验收人计算结果为 `newcheck`，实际 `monitor_ping` 的收件人仍为 `qa`。

[验收人计算](../internal/swarm/completion.go#L17)优先使用待处理整体验收的成员 ID。[监控循环](../internal/swarm/monitor.go#L188)直接读取交付上的原始 `VerifierID`，并[按交付编号去重](../internal/swarm/monitor.go#L345)。仅替换收件人仍可能让旧提醒压制改派后的提醒。

**验收条件**　查询、提醒和裁决使用相同的有效验收关系。改派前已经提醒过原验证员时，新验证员仍应能收到一次提醒。验收结束或任务失效后应停止提醒。

## 三、状态机清单

下表按状态归属列出主要转换与源码入口。同一行包含相互依赖的子流程，箭头表示常见路径，分支条件见同一行说明。

### 01–06　任务、轮次与结单

| 编号 | 职责 | 状态与关键约束 | 入口 |
| --- | --- | --- | --- |
| 01 | 任务生命周期 | 存在合入暂停时为 `waiting_merge`，其次根据待答问题、阻塞成员和返工计数判断是否进入 `waiting_confirmation`，其余开放任务为 `active`。完成、取消和归档由各自命令写入 | [syncTaskStatus](../internal/store/delivery.go#L412) |
| 02 | 轮次与身份 | 无成员、无消息的空任务可原地复用。仅 `completed` 可显式重开，轮次加一，旧合入暂停退出待办。归档恢复仍是原轮 | [ReopenTask](../internal/store/entities.go#L226) · [复用](../internal/store/entities.go#L279) |
| 03 | 展示阶段 | 从关闭状态、忙碌成员、暂停、问题、交付和验收人可用性推导 `phase`。`stale` 独立标记 | [lifecycle](../internal/swarm/lifecycle.go#L19) |
| 04 | 活跃度与归档 | 无人在执行时，按任务更新时间、成员更新时间和最近活动的最大值计时。满 24 小时标记，满 7 天可自动归档。恢复前复核写入占用 | [RoundActivity](../internal/store/lifecycle.go#L14) · [定时检查](../internal/swarm/monitor.go#L123) |
| 05 | 结单资格 | 未答问题、合入暂停、缺交、强制验收未完成、返工或执行中均可阻塞。允许随结单撤下符合条件的指派，检查失败则一起回滚 | [remainingWork](../internal/swarm/completion.go#L62) · [结单事务](../internal/store/board.go#L51) |
| 06 | 操作互斥 | 同一任务的合入、结单、取消、重开在执行期间互斥。`roundChanges` 随操作结束释放，归档和移除工作树另用 `checkoutMu` 协调 | [beginRoundChange](../internal/swarm/completion.go#L179) · [锁的范围](../internal/swarm/coordinator.go#L54) |

**五个字段分别回答不同问题。** `status` 决定生命周期允许的操作，`phase` 表示当前协作阶段，`verification` 汇总已记录的验收结果，`ready_to_complete` 表示记录层是否就绪，`next_action` 给出负责人下一步。单项查询与任务列表共用[阶段计算](../internal/swarm/status.go#L104)，实际结单再做[版本复核](../internal/swarm/completion.go#L186)。

| 典型情况 | 允许出现的组合 | 解释 |
| --- | --- | --- |
| 一人提问，另一人仍在执行 | `status=waiting_confirmation`，`phase=running` | 执行中的成员优先决定展示阶段。详情仍列出问题 |
| 新任务只有未配对的有效报告，成员均已空闲 | `ready_to_complete=true`，`verification=unverified` | 负责人可以结单，系统不会自动补一条通过裁决 |
| Git 文件在通过验收后被修改 | 状态页仍可能显示 `ready_to_complete`，实际结单返回 `sha_drift` | 状态查询不调用 Git |
| 完成后尝试合入并遇到冲突 | `status=completed`，同时存在 `waiting_merge` 记录 | 完成后的合入仍可暂停。下一轮不会继承该暂停 |

### 07–12　成员、会话与调度

| 编号 | 职责 | 状态与关键约束 | 入口 |
| --- | --- | --- | --- |
| 07 | 成员生命周期 | 成员、首张指派和初始游标一起落库。正常执行按 `starting → running → idle` 流转，异常进入 `failed` 或 `quota_exhausted`，手动停止进入 `stopped` | [注册](../internal/store/entities.go#L390) · [回合结束](../internal/swarm/workers.go#L602) |
| 08 | Runner 所有权 | 注册 → 打开会话 → 执行或等待唤醒 → 取消并退出。旧实例退出时核对当前实例，避免移除替代者的授权 | [注册和替换](../internal/swarm/workers.go#L297) · [退出](../internal/swarm/workers.go#L444) |
| 09 | 会话恢复与切换 | 重查预设和写入名额。同驱动且配置兼容时优先恢复。恢复失败或需要重置模型时，新会话接收获准读取的历史和待办 | [恢复判断](../internal/swarm/workers.go#L165) · [交接上下文](../internal/swarm/worker_handoff.go#L61) |
| 10 | 唤醒与自动恢复 | 已有 Runner 时合并唤醒信号。已停止或额度耗尽的成员可被明确点名的非送验消息恢复。广播和单纯送验不会自动恢复它们。失败成员需显式重试 | [wakeAddressedWorkers](../internal/swarm/workers.go#L695) |
| 11 | 澄清与阻塞 | `clarification` 没有对应的 `reply_to_seq` 即为未答。多条问题可分别答复，最后一条解决后解除等待。停止成员不删除问题 | [AppendQuestionOrReply](../internal/store/notifications.go#L30) |
| 12 | 执行中修订 | 原生注入得到确认后纳入本回合。要求另发提示时保留排队。驱动不支持注入时，修订等已报告工具全部结束再中断接续，普通进度继续排队 | [runTurn](../internal/swarm/steering.go#L73) |

**恢复时需要分别确认三件事。** 成员记录是否允许调度，内存中是否有仍持有该成员的 Runner，原生会话是否成功恢复。`idle` 只描述成员记录，`stopped` 也不能证明所有问题已答复。F2 展示了只看成员状态的后果。

### 13–18　指派、交付与验收

| 编号 | 职责 | 状态与关键约束 | 入口 |
| --- | --- | --- | --- |
| 13 | 指派 | 编号后等待交付。实现、独立报告、验证员常驻指令和整体验收有不同完成条件。未送验指派只有满足成员状态、角色和配对条件才能撤下 | [指派落库](../internal/store/delivery.go#L26) · [CanDiscard](../internal/protocol/types.go#L261) |
| 14 | 修订 | 保留指派编号，原交付及相关待验组失效，清空当前交付编号。重交时在事务中核对最新 `revision_seq` | [AppendRevision](../internal/store/delivery.go#L96) · [修订校验](../internal/store/delivery.go#L190) |
| 15 | 交付 | 每次送验创建独立编号。`pending` 可被判为 `pass`、`fail`、`discard`，或在允许免验的结单中转为 `unverified`。修订或重交会使旧交付变成 `superseded` | [AppendDelivery](../internal/store/delivery.go#L158) · [结单处理](../internal/store/board.go#L108) |
| 16 | 验收归属 | 默认由交付的验证员或负责人处理。整体验收优先，绑定验收指派、完整交付集合和派验版本。重叠派验会替换原先仍待处理的组 | [验收人](../internal/swarm/completion.go#L17) · [覆盖检查](../internal/store/delivery.go#L260) |
| 17 | 返工与升级 | 计数按作者累计，跨该成员的指派共享。一次组裁决对每位作者最多计一次。失败递增，通过或弃用交付时清零。默认第 3 次失败升级 | [计数写入](../internal/store/delivery.go#L381) · [消息路由](../internal/swarm/delivery.go#L256) |
| 18 | 验收版本 | 同一检出上的已验实现应具有一致的版本类型和 `verified_ref`。不一致时要求整体验收或重交。整组复验可重新裁决此前通过的交付 | [版本汇总](../internal/swarm/completion.go#L142) · [裁决事务](../internal/store/delivery.go#L283) |

**如何解释一张 `pending` 指派？** 先看 `covered_submits` 和 `latest_submit_seq`，再看有效验收人、角色与任务的 `lead_completion`。同一枚举对应的下一步有明显差异。

| 记录组合 | 当前责任人和动作 |
| --- | --- |
| `covered_submits` 非空 | 指定验证员检查整个集合，须引用整体验收指派号 |
| 没有交付，属于验证员第一张常驻指令 | 验证员等待送验，作出裁决即可完成这张指令，无需额外报告 |
| 没有交付，属于普通指派 | 原成员提交成果。若存在修订，携带最新修订号 |
| 已交付，有有效验收人 | 该验收人裁决。临时离线不自动转交负责人 |
| 已交付，无强制验收，`lead_completion=false` | 负责人需作出裁决。迁移前任务保留原策略 |
| 已交付，无强制验收，`lead_completion=true` | 负责人可验收，也可在其余条件满足时以未验证结果结单 |

验证员指派上的 `pass` 表示已履行检查职责。被检查的实现可以同时为 `fail`。统计通过率时应区分这两类记录，参见[裁决写入顺序](../internal/store/delivery.go#L327)。

### 19–24　消息、通知与监控

| 编号 | 职责 | 状态与关键约束 | 入口 |
| --- | --- | --- | --- |
| 19 | 受众与路由 | 发帖时确定隔离轮次的受众。`to` 决定唤醒对象。读板、按号查询和恢复需服从成员身份及轮次限制 | [可见性](../internal/store/board.go#L218) · [接收人](../internal/swarm/coordinator.go#L624) |
| 20 | 成员消费 | 读取定向消息后推进 `last_read_seq`。调用成功返回后再推进 `last_processed_seq`。失败时待处理消息可重放 | [双游标](../internal/store/board.go#L455) · [消费时机](../internal/swarm/workers.go#L620) |
| 21 | 负责人通知 | 过滤仍可处理的消息。默认 `wait` 原子领取并推进 `lead_wait_seq`，并发领取者竞争同一条记录。显式提供 `since_seq` 只回放 | [有效性与领取](../internal/store/notifications.go#L77) · [waitPosts](../internal/swarm/events.go#L307) |
| 22 | 多任务增量查询 | 调用方保存 `since_seqs`。初次读取最近五条，续查按序号递增翻页，可长轮询。关闭任务在本次返回后退出 `next` | [readOverview](../internal/swarm/overview.go#L110) |
| 23 | SSE 实时流 | 订阅 → 按事件 ID 回放 → 推送 → 断开。进程只保留最近 256 条事件，慢订阅者可能丢失队列中较早的事件 | [EventBus](../internal/swarm/events.go#L32) · [客户端](../internal/client/sse.go#L54) |
| 24 | 缺交与静默提醒 | 正常结束却缺交时，按指派或最新修订编号持久化去重。静默监控另按空闲窗口和交付编号去重，部分去重数据仅在内存中 | [FinishWorkerTurn](../internal/store/idle_delivery.go#L24) · [checkIdleTask](../internal/swarm/monitor.go#L163) |

普通 `status` 和 `board` 不消费负责人通知。`wait` 只回放当前仍有处理价值的消息，因此即使显式从零开始，也可能看不到已经答复的问题。审计历史应查消息板。SSE 的事件 ID 与消息板序号独立，断线恢复时需要重新读取持久化状态。

### 25–27　工作树、版本与合入

| 编号 | 职责 | 状态与关键约束 | 入口 |
| --- | --- | --- | --- |
| 25 | 工作树选择与占用 | `auto` 结合当前写入者选择共享或独立检出。跨任务按实际检出路径检查占用。注册、追加实现指派、修订和重试都会复核 | [派工](../internal/swarm/spawn.go#L79) · [writerClaims](../internal/store/entities.go#L660) |
| 26 | 版本锚点与合入 | 报告使用 `report`，非 Git 使用 `unversioned`，共享 Git 或独立草稿使用 `tree`，独立干净新提交使用 `commit`。仅最后一种通过验收后可进入合入流程 | [Anchor](../internal/worktree/worktree.go#L358) · [MergeWorker](../internal/swarm/completion.go#L277) |
| 27 | 资源回收 | 当前开放轮和归档轮保留检出。普通清理复核路径、分支、干净程度和合入关系。验证临时目录可跨重试复用，在完成或取消时回收 | [清理资格](../internal/swarm/worktrees.go#L100) · [验证目录](../internal/worktree/verification_output.go#L42) |

**三个容易混淆的判断**

- **其他任务能否写入？** 开放轮中，未弃用的实现指派通常保留跨任务占用。只有成员处于 `failed`、`quota_exhausted` 或 `stopped` 且没有当前交付时，这张指派才释放占用。空闲成员仍占用目录。归档会释放占用，恢复时重新检查。
- **能否合入？** 须有明确授权和目标分支，指定 SHA 同时匹配所选成员的 `HeadSHA` 和 `VerifiedSHA`，所选分支有有效的已验提交且无未决整体验收。Git 还要复核实际检出、工作区和快进关系。版本漂移、目标工作区有改动、无法快进可产生[暂停记录](../internal/store/board.go#L524)。
- **能否移除检出？** 归档虽然释放写入占用，仍保留可恢复的检出。弃用候选也保留文件和分支。清理预览不会授权执行，实际移除时会重新检查活动或归档任务的引用及已安装 Skill 的依赖。受管清理、强制清理和孤儿清理各有独立条件，见[清理入口](../internal/swarm/worktrees.go#L20)。

### 28–32　驱动、授权、证据及外围流程

| 编号 | 职责 | 状态与关键约束 | 入口 |
| --- | --- | --- | --- |
| 28 | 驱动和会话池 | 并发打开同一成员时串行化。握手、加载或新建、配置、执行、取消、排空、关闭分别受连接和回合状态约束 | [ClientPool](../internal/acp/pool.go#L162) · [ACP](../internal/acp/driver.go#L89) · [Pi](../internal/acp/pi_driver.go#L975) |
| 29 | 预设与权限 | 全局配置、项目覆盖、合成 `self`、允许列表共同确定可用选择。启动时签发内存授权，停止或替换时撤销。工具权限按请求单次处理 | [预设解析](../internal/profile/profile.go#L161) · [成员授权](../internal/swarm/workers.go#L32) · [权限处理](../internal/daemon/adapters.go#L125) |
| 30 | 模型目录 | 目录按工作目录与驱动缓存。相同查询合并，成功缓存 30 分钟，错误缓存 30 秒。显式刷新可重新探测。建任务和预览不会预热目录 | [catalogEntry](../internal/swarm/catalog.go#L47) · [选择校验](../internal/swarm/catalog.go#L192) |
| 31 | 证据采集与检索 | 前台会话绑定到任务、根目录和轮次。事件按绑定代次检查、过滤、去重、入库和索引。停止采集保留记录，清除覆盖所有轮次及受影响的会话恢复引用 | [控制与采集](../internal/swarm/context.go#L146) · [存储](../internal/store/context.go#L49) · [清除](../internal/store/context.go#L259) |
| 32 | 服务与客户端 | 服务租约、迁移、请求取消、组队、观察页轮询和版本替换各有独立生命周期。其失败或重启不直接裁决交付 | [守护进程](../internal/daemon/daemon.go#L396) · [MCP](../internal/mcp/server.go#L167) · [组队](../internal/team/team.go#L146) |

下列子流程影响故障定位，单独列出以便查找。

| 子流程 | 需要区分的状态 |
| --- | --- |
| [ACP 取消](../internal/acp/driver.go#L394)和 [Pi 回合](../internal/acp/pi_driver.go#L1062) | 已请求中止与对端确认结束有时间差。无法确认时关闭会话。Pi 的修订入队后还需匹配实际消费回执 |
| [OpenCode 启动](../internal/acp/opencode.go#L37) | 新会话缺少专用模式或成员工具列表确认时可重建一次。已发出的提示不会因此重放 |
| [前台模型识别](../internal/codexsession/model.go#L161)与[用量](../internal/daemon/usage.go#L23) | Codex 按活动回合确定模型，[Antigravity](../internal/agysession/model.go#L139) 按工具步骤关联模型回复。使用量按原生会话续计，回合结束时写入调试表 |
| [证据补全](../internal/swarm/context.go#L214)与[索引](../internal/store/context_index.go#L21) | 后台命令启动回执等待匹配的完成事件。补全内容超过配额时可回退到预览。索引和用量跟随记录增删 |
| [客户端启动](../internal/client/daemon.go#L19)与[数据库](../internal/store/migrations.go#L219) | 健康检查、按需启动、就绪轮询和版本冲突是不同结果。数据库迁移保留旧任务验收策略，[写事务](../internal/store/store.go#L204)对锁竞争做有限重试 |
| [组队](../internal/team/team.go#L146)与[观察页](../web/taskview/page.js#L447) | 两次派工之间可能部分失败，已创建的任务保留。页面轮询快照、增量追加消息，换轮时清空旧消息和筛选状态 |
| [客户端接入](../cmd/swarx/cmd_setup.go#L204)、[项目钩子](../cmd/swarx/cmd_context_hook.go#L186)与[发行安装](../scripts/install-cli.sh#L29) | 区分未安装、受管、已修改和冲突。发行安装暂存并校验，再替换旧版本，失败时尝试恢复。[发布工作流](../.github/workflows/release.yml#L58)在构建完成后按标签事件决定是否发布 |

## 四、需要继续验证的边界

以下项目没有计入四个已复现问题。

| 边界 | 已知事实 | 建议验证或保留的行为 |
| --- | --- | --- |
| 快照的一致性 | [taskState](../internal/swarm/status.go#L68) 分次读取任务、成员、指派和交付。部分查询跟随当前轮，另一些使用先前读到的轮号 | 在读取任务后并发完成、重开并派同名成员。检查返回结果是否混入不同轮次。若复现，再评估读事务或校验轮次后重读 |
| 失败与通知 | [handleTurnError](../internal/swarm/workers.go#L666) 分两次写入成员失败和升级消息 | 在两次写入之间模拟进程退出，比较重启后的 `status` 和 `wait`。若要求二者同时可见，应放入同一事务 |
| Git 与 SQLite 的边界 | [Git 合入](../internal/worktree/worktree.go#L545)和[结果登记](../internal/swarm/completion.go#L321)分开执行，代码已考虑目标恰好位于预期 SHA 的重试 | 模拟 Git 成功后、登记前退出。重新核对授权、目标分支和已验 SHA，再验证重试能清除旧暂停记录 |
| 空任务结单 | 空任务显示 `not_started`，但没有指派时允许显式完成。[发行冒烟检查](../scripts/verify-release.sh#L109)依赖该行为 | 保留兼容性。若未来收紧结单条件，需要同步调整调用方和验收约定 |
| 任务失败状态 | 协议定义了 [TaskFailed](../internal/protocol/enums.go#L22)，本次未找到正常业务入口将任务写成该状态 | 区分协议兼容值和可达状态。成员失败不应直接推断为整个任务失败 |

## 五、建议修复顺序与验证方法

1. **先处理 F1 和 F2。** 让决定返工次数的事务同时决定通知对象，让重试和自动恢复共用未答问题检查。验收时同时检查持久化状态、负责人通知和实际发出的模型调用。
2. **再处理 F3 和 F4。** 对同一轮的交付明确计算当前验收人、有效验收组和仍可执行的消息。复用这套判断生成待办、自动投递和监控提醒，保留历史消息的查询能力。
3. **最后验证跨系统的一致性。** 用并发换轮和进程中断测试确认快照及恢复行为。优先在现有的 `store` 和 `swarm` 分层内统一规则，避免给同一事实再增加一份可独立修改的状态字段。

### 验证记录

- **现有测试通过。** 在 Go 1.27.3、darwin/arm64 下，先运行返工、澄清、重试、修订、监控、等待、归档与结单相关的 9 项定向测试，再运行整个协调器包。可在仓库根目录运行 `CGO_ENABLED=0 go test -mod=readonly -count=1 ./internal/swarm` 复核现有测试。
- **复现方式**　使用 Go 的 `-overlay` 临时加载观察用例，复用[协调器测试工具](../internal/swarm/swarm_test.go#L205)、临时 SQLite 和模拟工作树。F1 使用两个并发调用及串行对照，F2 使用模拟会话捕获实际提示，F3 读取成员队列并尝试旧裁决，F4 直接触发一次静默检查。四项均重复 10 次。用例断言的是当前异常表现，未纳入仓库，常规测试命令不会运行它们。
- **验证边界**　未使用真实模型、用户任务库或生产守护进程，未执行实际 Git 合入、安装升级或全仓端到端测试。驱动、界面和部署流程的说明来自源码审阅。

| 复现场景 | 最接近的现有测试 | 应补充的组合 |
| --- | --- | --- |
| F1 | [返工升级与通过后清零](../internal/swarm/swarm_test.go#L872) | 同作者、不同交付、并发跨越阈值 |
| F2 | [等待全部答复](../internal/swarm/clarifications_test.go#L80) · [停止后的定向恢复](../internal/swarm/swarm_test.go#L642) | 未答问题与停止、定向恢复同时存在 |
| F3 | [修订撤销待验组](../internal/swarm/revision_test.go#L110) | 撤销后同时断言成员队列、历史可见性和旧裁决 |
| F4 | [验证员静默提醒](../internal/swarm/handoff_stall_test.go#L181) | 改派前后分别触发监控，验证接收人和去重范围 |
