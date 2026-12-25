# 消息板与交付验收

每轮任务共用一块消息板。**需要独立判断时，在派工前设置 `isolated=true`。** 想让某位成员采取行动，显式填写 `to`。正文里的 `@名字` 只是文字。聊天窗口可以更换，任务和轮次由守护进程记录。

## 哪些人能读到消息

| 操作 | 默认轮次 | 独立轮次 |
| --- | --- | --- |
| 成员发布普通进度 | 全员可读。未指定收件人时不唤醒成员 | 本人和负责人可读。只能定向通知负责人 |
| 负责人派工或答复 | 全员可读，目标成员收到通知 | 负责人和对应成员可读 |
| 成员送验 | 全员可读。配对验证员收到通知，无配对时交负责人 | 作者、负责人和配对验证员可读 |
| 验证员裁决 | 全员可读。失败时唤醒作者，通过或达到返工上限时通知负责人 | 裁决者、作者和负责人可读 |
| 证据共享 | 仅显式启用后，获准的本轮成员按需检索 | 相同。不要把需要保密的独立答案导入共享证据库 |

负责人可以查看原始消息。普通读板只返回本轮内容，负责人可以按具体编号回查早前轮次。后台按编号、按游标和会话恢复时都受本轮成员身份限制。共享文件系统、Git 历史和已经交给外部客户端的文本不在消息隔离范围内。

## 两轮盲审与讨论

在项目目录中运行以下命令，用实际任务 ID 替换 `TASK`。`team` 默认创建两个互相隔离的只读评审指派。`--detach` 让终端在派工后返回。

```sh
swarx team --agent codex --detach "独立审查 CSV 引号转义，给出反例及证据"
swarx status --task TASK
swarx board --task TASK
```

每位成员用 `worker_submit` 提交报告。新任务中，负责人收齐两份独立报告后可以直接结单。若要记录正式验收，在结单前用 `swarx verdict --task TASK --delivery-seq D1 --result pass --summary "核验依据"` 裁决对应交付。

```sh
swarx complete --task TASK --summary "已收到两份独立报告"
swarx reopen --task TASK --goal "仅讨论带换行字段是否需要转义"
swarx spawn --task TASK --name trace --profile self --initial-assignment review --brief "检查换行字段的规格和调用方"
swarx spawn --task TASK --name probe --profile self --initial-assignment review --brief "用换行字段检验读写往返"
swarx post --task TASK --to trace,probe --body "请讨论换行字段的预期行为，并引用各自证据"
```

重开默认使用共享消息板。同名成员获得新身份，不能读上一轮的报告。负责人只转发需要讨论的分歧。重开时继续使用 `--isolated` 可以让下一轮也保持独立。

## 派工、验收与等待

- **派工。** `spawn` 一次生成一张带编号的指派。修改原任务用 `post --kind revision --assignment-seq 1 --body "补查空输入"`。发出补充要求后，原交付立即失效，历史可查。若最新修订是看板第 7 条，原成员用 `assignment_seq=1, revision_seq=7` 重交，漏填或填旧编号都会被拒绝。无修订时省略 `revision_seq`。定向 `progress` 优先送入当前轮，驱动不支持时排队，不要求重交。收到 `idle_without_delivery` 时，按指派编号查明缺少交付的原因。新增独立工作用 `post --kind assignment --assignment-type implementation --to NAME --body "…"`。调查和评审使用 `review`。
- **澄清。** 成员调用 `worker_ask_lead` 提出问题。负责人用 `post --kind reply --reply-to-seq NUMBER --body "…"` 回答。所有问题都已回复后，成员才继续工作。
- **送验。** 配对验证员停止时，送验保留给原成员。重试后验证员收到原编号和证据。`fail` 把问题发回原作者，返工沿用指派编号，产生新交付编号。旧裁决不能覆盖新交付。
- **整体验收。** 负责人向验证员发出 `review` 指派，用 `--covered-submits 5,8` 指定交付编号。共享目录由共享验证员检查派验时的 Git 树。独立分支只允许合并检查同一作者在该分支上的交付，须包含最新送验编号，树快照和提交分开验收。验证员在派验帖的 `worktree_path` 上按 `ref_sha` 检查全部要求，用 `worker_verdict` 提供 `review_assignment_seq`、完整的 `delivery_seqs`、结论和证据。派验生效期间，逐条裁决或只弃用部分交付会返回 `conflict` 并指出整体验收编号。重新派验后必须使用新指派编号。独立消息轮次仍限原配对验证员，无法统一派验时请作者在最终版本上重新送验旧指派。
- **候选。** 用户选择胜者后，负责人按交付编号 `discard` 落选项。独立工作树的未提交改动用 `worker_submit` 交付树快照，负责人用 `swarx diff --task TASK --worker NAME` 查看差异。若放弃尚未送验的候选，先答复该成员的未决问题，停止仍在运行的候选，再用 `verdict --assignment-seq NUMBER --result discard --summary "原因"` 弃用草稿。文件、工作树和分支都会保留。
- **结单。** 新任务 `task.lead_completion=true`，未配对的交付可直接 `complete`。已派验、未交付和被打回的工作仍须处理。包含实现指派时，必须保留至少一份实现交付。旧任务重开后仍须逐项验收。若已有交付覆盖目标，可在 `complete` 时显式指定 `discard_assignments` 撤下未交付、未配对且已停止或空闲的普通指派，并在 `summary` 说明原因。任一检查失败则不撤下。未完成的任务可归档以释放共享目录。结单时未验收的交付标为 `unverified`，不能据此合入。
- **中断。** 用户明确决定放弃未完成任务时，执行 `swarx cancel --task TASK --reason "原因"`。取消会记录 `task_cancelled`、停止成员并保留工作树和原裁决。任务进入终态 `cancelled`，无法重开或转为完成。旧的 `complete --interrupt` 和 MCP `interrupt` 参数已移除。
- **查看结果。** `swarm_status` 默认返回紧凑状态，`verification` 表示本轮记录的验收情况。可取 `unverified`（未验收）、`pending`（等待验收）、`passed`（已通过）、`failed`（未通过）或 `mixed`（部分已通过或验收版本不一致）。`swarm_status` 和单任务 `swarm_wait` 传 `detail=true` 可查看完整信息，提交和裁决原文按帖号查阅。
- **等待。** `status`、`board` 和 `view` 不消费待办。`wait` 默认从服务端等待游标继续。`wait --since-seq 0` 从本轮开头重放仍有效的事件，不推进默认游标。按页读板时，用返回的 `latest_seq` 获取下一页。
- **多任务等待。** 用 `swarm_wait` 传入 `{"task_ids":["a","b"]}`，或执行 `swarx --json wait --task a --task b`。任一任务有待办即返回，每个就绪任务按输入顺序各返回一条摘要，只推进相应任务的游标。超时返回 `events: []`。再次等待可取下一条。需要原文时，按返回的 `task_id` 和 `seq` 调用 `swarm_board`，将编号放入 `seqs`。重放请单独使用 `task_id` 和 `since_seq`。

## 多任务总览和异常恢复

前台第一次调用 `swarm_status({"task_ids":["A","B"]})`，一次查看两个任务的待办、缺交编号、成员最近活动和每项任务最近五条有效通知。需要原文时按任务和帖号读板。继续等待时，把返回的 `next` 原样传给 `since_seqs`，例如 `swarm_status({"since_seqs":{"A":12,"B":31},"timeout_seconds":60})`。终端用法如下。

```sh
swarx --json status --task A,B
swarx --json status --since-seqs '{"A":12,"B":31}' --timeout 60
```

首次查询的 `earlier` 表示还有更早的通知，可从序号 0 重读。本轮增量按时间顺序返回，遇到 `more` 立即用新的 `next` 续读。任务关闭后自动退出 `next`。总览不会消费 `wait` 队列，建议选一种方式持续跟进，避免重复处理。出现 `ready_to_complete` 时仍须核对实际目标，结单时还会复查已验收版本。

收到额度提示后，等待恢复或切换到获准的配置。若新成员的报告 #11 已覆盖旧的独立审查指派 #3，先核对报告并停止仍在执行的旧成员，再执行以下操作。

```sh
swarx verdict --task A --result discard --assignment-seq 3 --replacement-seq 11 --summary "替代报告覆盖相同检查"
```

独立审查不再需要时可省略替代编号。已交付的工作仍按交付编号裁决。不能借此跳过配对验收或整体验收。若成员把新结果误交到已有报告的旧指派，按错误提示改用新编号。确需替换旧报告时，用 `previous_delivery_seq` 确认要替换的交付。

## 自动复验

```sh
CGO_ENABLED=0 go test -count=1 ./tests/e2e -run 'AssignmentRouting|BlindReview|FanOut|BestOfThree|CSVRepair'
CGO_ENABLED=0 go test -count=1 ./internal/daemon -run 'CombinedReview|Discard|MergeRequires|FreshHandoff|WaitExplicitZero'
```

[协作测试](../tests/e2e/assignment_e2e_test.go)通过本地守护进程、SQLite 和 MCP 核对实际可读的报告及等待事件。[工作流测试](../tests/e2e/csv_export_e2e_test.go)使用测试驱动、临时 Git 仓库和真实 CSV 测试，检查返工、分支保留和快进合入。[早期通信设计讨论](agent-communication.md)保留了历史实验背景。
