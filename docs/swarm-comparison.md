# Swarx 与 Antigravity Swarm 的协作机制对比

> 下文保留 Antigravity 的原调查结果。Swarx 部分按 v2 更新，具体操作见[通信与验收指南](communication-results.md)。

作者提交证据，验证员用同一份样本复测，失败时直接找原作者。Antigravity 用这条路径排查了 PDF 导出乱码。Swarx 的 CSV 端到端测试也覆盖了这条路径，并在合入时核对送验版本。[PDF 案例](https://x.com/i/article/2122991361402228736) · [Antigravity 实现调查](antigravity-swarm-plugin.md) · [CSV 端到端测试](../tests/e2e/csv_export_e2e_test.go)

## 一次交接如何完成

| 环节 | Antigravity Swarm | Swarx |
| --- | --- | --- |
| 派工 | 协调者为成员创建独立会话。任务书同时进入成员首轮消息和公共黑板。 | 负责人通过 CLI 或 MCP 派工。先保存带编号的指派，再把任务目标、约定、工作区、成员和指派交给对应客户端。[派工](../internal/swarm/spawn.go) · [交接](../internal/swarm/worker_handoff.go) |
| 发帖与取证 | 黑板按序追加。成员可按楼层读旧帖；点名个人或频道用于交接，其他成员仍可按可见范围回查。 | 每轮一块消息板。普通轮全板可读，隔离轮限制成员可见内容。可按编号 `seqs` 回查，或按 `since_seq` 和 `limit` 增量读取。`worker_diff` 查看获准的变更。[消息板存储](../internal/store/board.go) · [成员工具](../internal/mcp/tools_worker.go) |
| 等待与唤醒 | 成员通常只因点名而醒；等待时传自己实际读到的楼层。面板结合会话执行记录判断成员是否在工作。 | 成员待机时不调用模型。只有明确的收件人、送验、返工或答复会唤醒成员。问题全部答完后，成员才能继续处理积压消息。[回合调度](../internal/swarm/workers.go) · [澄清记录](../internal/store/notifications.go) |
| 返工与合入 | 验证员引用失败样本并点名作者。用户可以沿帖子回看修复、复验和完成说明。 | `worker_submit` 带上样本、命令和版本，`worker_verdict` 引用交付编号。失败回到作者，连续失败达到上限后交给负责人。独立分支合入还需核对用户授权、目标分支及已验提交。[验收](../internal/swarm/delivery.go) · [合入](../internal/swarm/completion.go) |
| 观察与恢复 | 只读侧车展示黑板、名册和执行活动。内置概览用计划描述目标和分工，从帖子取进度，另保留 narrator 视图。 | CLI、MCP 与本地观察页共用[任务快照](../internal/swarm/status.go)。SQLite 保留成员游标和待办。`swarm_wait` 单独等待可行动事件。[等待](../internal/swarm/events.go) · [事件流](../internal/client/sse.go) |

## 三个可复验的交接场景

- **送验版本变化。** 作者返工后重新送验。旧编号的裁决无效，合入前提交或工作目录再变化也会暂停合入。[真实 Git 合入测试](../internal/daemon/verification_merge_test.go)
- **澄清期间收帖。** 两个问题只答了一个时，普通消息留在板上。最后一个问题答完，下一回合同时收到答案和积压帖子。[在线成员回合测试](../internal/swarm/clarifications_test.go)
- **独立复验。** 验证员根据交付里的工作路径、命令和样本复测。进程退出后，重新启动的验证员仍能收到原交付。[CSV 端到端测试](../tests/e2e/csv_export_e2e_test.go) · [重试测试](../internal/daemon/team_test.go)

在仓库根目录运行以下测试。

```sh
CGO_ENABLED=0 go test -count=1 -run '^(TestMergeRequiresExplicitTargetAndLiveVerifiedVersion|TestLiveWorkerWaitsForAllClarifications|TestTeamVerifierRetryReceivesQueuedSubmission)$' ./internal/daemon ./internal/swarm
CGO_ENABLED=0 go test -count=1 ./tests/e2e -run CSV
```

## 本地协作的取舍

- **消息板与唤醒。** 本机 4 场 Antigravity 真实任务共 119 条帖子、0 条频道控制记录。Swarx 采用一个消息板和显式 `to`，用 `isolated` 支持独立盲审。前台主动运行 `swarx view --task TASK` 才会打开单任务观察页。[本地观察页](../web/README.md)
- **会话与权限。** 用户在原对话中确定授权，负责人组织工作。五个客户端都能用 `self` 或查询允许的模型。成员只能调用自己的工具，驱动在内存中处理一次性权限回调。[预设解析](../internal/profile/profile.go) · [防误操作](policy.md) · [MCP 隔离](../internal/mcp/server.go)
- **版本与验收。** 独立工作树用提交 SHA，共享 Git 目录用树对象 ID，非 Git 目录只记录人工或测试结论。合入只允许快进。弃用候选会解除该交付的结单阻塞，保留文件和分支。[工作树管理](../internal/worktree/worktree.go)
- **任务恢复。** 守护进程和 SQLite 保存交付、未答问题、合入暂停和等待游标。任意前台会话可继续任务。后台按本轮身份和访问范围恢复，不继承旧进程的权限。[状态存储](../internal/store/board.go) · [会话调度](../internal/swarm/workers.go)

[负责人工具](../internal/mcp/tools_lead.go)共 9 个。[成员工具](../internal/mcp/tools_worker.go)默认 6 个，显式共享证据且成员获准后增加 `worker_search_context`。[证据检索实测](context-results.md)记录了与关闭共享及字面检索的对照。
