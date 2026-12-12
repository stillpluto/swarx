# 通信拓扑与公开时机的实测结论

2026-12-12 · [原讨论](agent-communication.md) · [离线交互示例](communication-demo.html) · [复验命令](#复验命令)

**接口已定，适合即时共享。需要独立判断时，先隔离本轮，再让成员提交，按需公开证据。** 如果目标只是从几个独立答案中选一个，用 `late_fusion` 就能避免成员之间交换候选。本次测到的差别是每个人何时能读到什么，以及为此追加了多少条记录。选择建议基于这些差别。

## 三个人看到的内容

A、B、C 依次发一份假设，把样本单独填进 `evidence`。下表只看 B、C 从各自身份能否取回 **A 的材料**。使用同一套 Go 调度器和 SQLite，按楼层与正文核对结果。记录数只计该主题内的原稿和副本。

| 模式 | B 提交前 | B 提交后，C 尚未提交 | C 提交前 | C 提交后 | 主题帖子 |
| --- | --- | --- | --- | --- | ---: |
| 即时共享 `immediate` | 全文 | 全文 | 全文 | 全文 | 3 |
| 同步屏障 `barrier` | 隐藏 | 隐藏 | 隐藏 | 全文 | 6 |
| 同步屏障仅公开证据 | 隐藏 | 隐藏 | 隐藏 | 证据 | 6 |
| 最终汇总 `late_fusion` | 隐藏 | 隐藏 | 隐藏 | 隐藏 | 3 |

同步屏障一次追加三条副本，A 和 B 都要等 C。仅公开证据改变了内容范围，本例的帖子数保持不变。[三人对照](../internal/swarm/threads_test.go)

### 一个容易漏读的例子

在[独立调查验收](../internal/daemon/threads_test.go)中，A 提交了“写入回滚”的假设，B 尚未提交。A 的原稿位于第 5 楼。负责人随后单独给 B 发消息，B 的已读游标前进到第 6 楼。B 即使指定第 5 楼也读不到原稿，重建会话时也没有拿到它。

B 在第 7 楼提交自己的判断后，系统把两人的证据追加在第 8、9 楼。B 从第 6 楼继续读，可以拿到自己的原稿和两份证据。只有 B 订阅了证据，所以进入 B 新回合的是 A 的第 8 楼。A 可以拉取 B 的证据，C 看不到该主题。原稿里的假设、元数据、版本引用和引用列表没有跟着证据发出去。

这里运行了真实 Unix 套接字、HTTP、MCP、SQLite 和成员唤醒循环。外部模型由测试会话替代，读写旧值是固定样本。**还没有证据表明这种安排能提高真实缺陷的修复率，或跨厂商组合一定更强。** 帖子数无法折算成 token、费用或总耗时。原文规划的 20～30 个真实缺陷、隐藏验收集、同预算多次采样和交叉盲审仍需单独实验。

### 本机安装验收

安装后的 `swarx` 与主守护进程构建标识一致，健康检查返回 `threads_supported=true`。另用临时数据库和仓库内的 `tests/fakeacp` 启动 A、B 两个进程。负责人用 `custom` 分开设置写入者和读取者，只授予 B 读取权并订阅证据。第 3 楼在 A 的查询中为空，B 的查询返回第 3 楼。审计依次记录了创建、订阅、发布、路由和成员回合完成。最后关闭主题，任务状态为 `completed`。

## 从已有客户端使用

普通任务沿用原来的共享消息板。只需要一对成员讨论时，可直接建一个 `peer` 主题。若要约束整轮的普通消息、派工简报、交接和差异查询，请**在派出第一名成员之前**开启 `isolate`。已经读过的上下文无法撤回。

以下为负责人在已授权的 Codex 会话中的 CLI 示例。先选一个有干净 Git 基线的工作区，创建任务，把返回的 ID 设为 `TASK`。仅验证实现时直接运行文末测试，无需启动模型。

```sh
swarx --json create-task --lead-agent codex --title "旧值调查" \
  --goal "用相同输入解释写入 2 后仍读到 1 的原因。只读调查，先交可验证预测。"
swarx thread isolate --task "$TASK"
for member in a b; do
  swarx --json spawn --task "$TASK" --name "$member" --role general \
    --profile self --foreground-model current --worktree on \
    --brief "先结束本回合等待开始通知。仅使用给定样本和自己的工作树。"
done
swarx --json status --task "$TASK"
```

核对两人的 `worktree_scope` 为 `isolated`，`base_sha` 一致，样本和权限范围相同。若工作树回退到共享目录，先解决隔离问题。建好主题后再通知成员开始。

```sh
swarx thread create --task "$TASK" --name cause --topology mesh --members a,b \
  --mode barrier --share evidence --subscribers a,b,lead --events evidence
swarx post --task "$TASK" --to a,b --body \
  '开始调查。用 worker_post 在 cause 提交一次。content 选 hypothesis，body 写假设和预测，evidence 仅写版本、输入、复现命令、预期和实际输出。'
swarx --json wait --task "$TASK"
swarx board --task "$TASK" --thread cause
swarx --json thread audit --task "$TASK" --name cause
```

MCP 负责人用 `swarm_thread`，对应字段为 `task_id`、`action`、`name`、`topology`、`members`、`mode`、`share`、`subscribers` 和 `events`。省略 `action` 等于 `list`。成员用 `worker_thread` 查看通路、订阅或退订，身份来自已绑定的成员凭据。成员发帖示例为下列 `worker_post` 参数。

```json
{
  "thread": "cause",
  "content": "hypothesis",
  "body": "怀疑缓存未失效。预测直读主库会得到 2。",
  "evidence": "输入 put(2) 后 get()。预期 2，实际 1。"
}
```

在已配置成员凭据的环境中，也可用 `swarx post --author WORKER --thread cause …`、`swarx board --worker-id WORKER --thread cause` 和 `swarx thread list --worker-id WORKER`。凭据由 `SWARX_WORKER_TOKEN` 传入，勿复制到正文或日志。所有选项放在位置参数之前。

## 选择通路

以下是 `swarx thread create --task "$TASK" --name X` 可追加的参数。成员名、ID 或带 `@` 的名字会解析成**本轮实例 ID**。当前负责人始终可以审计，发帖需要写权限。拓扑可以组合，新增主题会新增通路。需要收窄未来交流范围时，先关闭旧通路。

| 组织方式 | 参数示例 | 实际效果 |
| --- | --- | --- |
| 星型 | `--topology star --members a,b` | `X/1` 为负责人与 A，`X/2` 为负责人与 B |
| 固定双人 | `--topology peer --members a,b` | 双人主题，第三人无权加入 |
| 组内共享 | `--topology mesh --members a,b,c` | 组内所有人可直接读写 |
| 流水线 | `--topology pipeline --members a,b,c` | `X/1` 为 A → B，`X/2` 为 B → C。返工可另建反向通路 |
| 自定义方向 | `--writers a,b --readers c` | 省略拓扑默认为 `custom`。显式选择读写方，作者可回看自己的投稿 |

订阅适用于所有通路。下面的例子中，A 发布变更，B 和 C 都能读，只有 B 会自动收到证据通知。

```sh
swarx thread create --task "$TASK" --name api --writers a --readers b,c \
  --subscribers b --events evidence
```

### 为什么只留这五种通路和三种公开模式

- 需要下一位成员行动时，直接点名或订阅事件。随机传播（Gossip）依赖抽样和二次转发，不能保证负责验收的人收到更新，已移除。
- 共享黑板和分组原本就使用相同的读写名单。普通任务仍有公共板，每组可单独建立 `mesh`。层级关系可用多条 `peer` 通路组合。双人主题禁止邀请第三人，避免扩大双人讨论范围。
- 发布订阅是通知设置。产物协作用 `content=artifact` 和 `ref_sha` 描述版本，交付仍走送验流程。两者都不需要专属拓扑。
- 旧版 `after_submit` 允许先提交的两人提前交流。两人组和屏障的公开时间相同。上次三人对照中，个人提交后公开产生 8 条帖子，屏障为 6 条。当前小组协作优先保留可预测的统一公开时机。确需提前放行时，用 `advance` 记录原因，缺席者不会事后自动补入。
- `late_fusion` 保留不可覆盖的首稿，适合只让负责人比较独立候选。普通私信不约束每个人只能提交一次。

旧版已移除的拓扑或模式不能再新建。已有主题保留原帖可见范围、来源和审计，可回查或关闭。要继续讨论，请按本轮成员名单新建主题。旧帖不会自动转发到新主题。

## 公开、通知和验收

- **公开条件**。默认 `immediate`。分阶段主题使用同一组至少两名成员，每人只能交一次首稿。全员交齐后自动关闭。`barrier` 默认分享完整材料，选 `--share evidence` 时只复制独立证据字段和必要出处。`late_fusion` 只让投稿人和负责人读取各自原稿。修正判断、公开竞争假设或进入联合复核时另建主题，用 `cites` 关联自己获准读取的楼层。
- **订阅与事件**。默认不自动订阅。用 `thread subscribe --name X --member b --events evidence,artifact` 配置通知。可选类型有 `observation`、`evidence`、`hypothesis`、`conclusion`、`artifact`、`log`，省略事件过滤即关注全部。发帖的 `content` 默认值为 `log`。`unsubscribe` 停止未来的自动通知，直接指定有权读取的收件人仍然生效。普通主题按需用 `--to` 唤醒下一位行动者。
- **成员和生命周期**。仅即时的 `mesh` 可用 `invite --members c` 增加后续读写者，旧帖保持原受众。未交齐的屏障由负责人选择继续等待、`advance --reason "等候超时"` 让已交者交流，或 `close` 停止收稿。提前放行会记录缺席名单和原因。没有静默超时放行。重开任务从普通板开始，需要再次隔离和订阅。使用过主题或隔离的已结束轮次需要新建成员，避免旧会话带入上下文。
- **读取与审计**。`board --thread X` 和 `board --seqs 5,8` 不推进全局已读游标。分页用最后实际返回的序号续读，`latest_seq` 是全板上界，可能有不可见楼层。`thread audit` 可按主题过滤，保留跨轮事件及原序号。`publish` 和 `release` 记录产生的帖子，`routed` 记录通知对象，`delivered` 表示含该通知的成员回合成功返回，`read` 表示板查询返回了该帖，`cite` 是发布者显式引用。它们都不能证明模型采纳了某个观点。
- **交付**。在隔离轮中，普通成员消息默认只给本人和负责人看。其他成员间的交流用具名主题。送验走既有 `worker_submit_verify`，只发给负责人明确配对且可用的验证员，缺少配对时交负责人。实际验收用 `worker_report_verify` 或版本绑定的复核工单。失败交回原作者，重送后核对新版本。主题关闭、投票和一致意见都不能代替验收。
- **边界**。隔离覆盖 Swarx 的成员工具与受管消息，任务快照、全局事件流和完整审计仅面向前台。成员差异查询限定在本轮，隔离轮只允许自身独立工作树。没有提供操作系统级沙箱。共享文件、Git 历史、已经打开的会话、证据文本和负责人的转述仍可能泄露答案。订阅不会改变执行、审批或合入权限。旧守护进程不支持主题时，新客户端拒绝相关请求。

## 复验命令

在仓库根目录运行。测试使用临时数据库和本地测试会话，无需真实厂商账号。

```sh
CGO_ENABLED=0 go test -count=1 -v ./internal/swarm ./internal/daemon \
  -run '^Test(ExpandTopology|Thread|DaemonThreads)'
go test -race -count=1 ./internal/swarm ./internal/daemon \
  -run '^Test(ThreadConcurrentFreeze|ThreadScopedWorkflowAndRestart|DaemonThreads)'
```

[拓扑展开](../internal/swarm/topology_test.go)检查具体有向通路、缺省策略和非法授权。[通信场景](../internal/swarm/threads_test.go)检查不同公开时机、订阅与退订、可见分页、旧主题重启后的读取限制、缺席放行、并发冻结、重启回放和跨轮差异。[守护进程验收](../internal/daemon/threads_test.go)检查实际提示词、MCP、越权回查和同名重开。[命令行](../cmd/swarx/cli_test.go)及[客户端](../internal/client/client_test.go)另有错位选项、凭据不全与旧守护进程拒绝测试。
