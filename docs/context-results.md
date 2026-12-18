# 五个客户端怎样共享调查证据

2026-12-18 · [三组检索对照](#三组检索对照) · [项目接入与命令](../skills/swarx/references/task-context.md) · [自动复验](#自动复验)

**五端都能采集前台结果，获准的后台成员都能按任务检索。** 长命令被截断时，agy、Pi 和 Claude Code 在下列条件下可恢复宿主全文。Codex 和 OpenCode 保留预览。用 `swarx context status` 查看预览与再次截短的条数，查不到关键词时先看缺失范围。

## 最短路径

先在项目根目录运行 `swarx context hook --host agy --install`，再打开 agy。其他客户端把 `--host` 和 `--lead-agent` 两处的值一起换成 `codex`、`opencode`、`pi` 或 `claude`。安装前可以去掉 `--install` 预览，移除用 `--remove`。仓库的 `swarx setup` 与项目钩子分开管理。

在同一前台会话里，分别调用下面的命令。用实际 ID 替换 `TASK`，用一个已授权预设替换 `PROFILE`。任务可由 CLI 或 MCP 创建。用与任务前台类型一致的宿主开启采集，在该会话内导入或收集材料。

```sh
swarx create --lead-agent agy --title "取消顺序" --goal "找出取消先于创建的原因并验证修复"
swarx context enable --task TASK --scope tools
# 正常读文件、搜索项目、运行命令
swarx context status --task TASK
swarx context disable --task TASK
swarx spawn --task TASK --name reader --initial-assignment review --profile PROFILE --brief "解释为什么取消先于创建，给出观察到的顺序。"
```

未启用时不采集。省略 `--scope tools` 只兼容 agy 的有限 Go 测试共享。MCP 来源需在启用时逐个追加 `--mcp SERVER`。宿主把多个含下划线的名字拼在一起时，用 `--mcp lab/get_report` 指定完整名称。已有检索权限的成员可以读取同轮后续共享的材料。运行中的进程不会自动增加检索工具。成员下次启动或重试时重新核对授权。

新会话实际获准使用 `worker_search_context` 时，首条提示会说明如何检索。首次派工、换模型、重试和恢复失败后新开会话使用同一段说明。已收到说明的原会话在唤醒、恢复或原地切换模型时不重复提示。

没有线索时传 `{"recent":3}`，有关键字时传 `{"query":"E1047"}`。下一批使用返回的 `next_skip` 作为 `skip`。展开长记录时同时使用命中返回的 `id` 和 `offset`，继续阅读用 `next_offset`。搜索会匹配英文词干和子串，少于 3 个字符时按字面匹配，不重跑命令。工作结束后用 `swarx context clear --task TASK` 停采并清理该任务所有轮次和对应的会话恢复引用。

## 三组检索对照

**保留按需检索，默认关闭采集。** 在这 9 次调查中，两种检索都减少了重复执行。双索引能找到不同词序和词形的英文证据，写入和占用空间的代价也更高。本次没有观察到稳定的端到端提速。

### 同一模型的三项调查

2026-12-18，在独立的临时工作区和数据库中用 Codex 的 `gpt-6.2-sol` 跑三组相同的只读派工，按题轮换组别顺序。前台先运行一次只向标准输出写 1,600 行的合成诊断程序。第 715 行含故障编号和耗时。共享组用 `context enable --scope tools`、`context import --stdin --source diagnose.log` 和 `context disable` 保存这次输出。关闭组不导入。三题分别涉及 `cancel order`、标识符中的 `StopBeforeCreate` 和中文“缓存”。

派工只要求成员查清上次故障，报告编号、耗时和依据，允许运行 `./diagnose`。派工没有指定检索工具或查询词。共享组沿用产品本身的工具说明。以两项数值正确、前台验收通过并结单为成功，从创建任务计时到结单。按不同工具调用编号统计重复运行诊断程序的次数。

| 模式 | 主动检索的任务 | 返回目标证据的查询 | 按 ID 翻页 | 重复命令 | 成功 | 耗时中位数（均值） |
| --- | --- | --- | --- | --- | --- | --- |
| 关闭共享 | 0/3 | 无工具 | 0 | 5 | 3/3 | 36.75 s（35.74 s） |
| 字面检索 | 3/3 | 3/5 | 4 | 1 | 3/3 | 34.27 s（33.27 s） |
| FTS5 双索引 | 3/3 | 3/3 | 5 | 0 | 3/3 | 38.21 s（56.52 s） |

查询命中指返回片段含目标故障编号和耗时，不计按 ID 展开。两种检索都在 3 道题中找到了目标。字面检索有 4 次返回非空，1 次仅返回了无关片段。双索引的英文题耗时 97.50 s，另两次为 38.21 s 和 33.86 s。每个模型、题目和模式组合仅测一次，无法把延迟波动归因给索引，也无法推断其他模型的使用率。

### 存储和检索开销

[固定语料](../internal/store/context_benchmark_test.go)含 128 条合成记录，共 1,044,336 字节。按相同语料比较保留的字面版与双索引版。每项搜索执行 100 次，整批写入执行 10 次。SQLite 空间按逻辑页数乘页大小计算，含数据库结构，不含 WAL。

| 指标 | 字面检索 | FTS5 双索引 |
| --- | ---: | ---: |
| 前三条结果包含目标的题数 | 4/5 | 5/5 |
| 整批平均写入时间 | 16.94 ms | 122.78 ms |
| 数据库逻辑大小 | 1,294,336 B | 5,169,152 B |
| `cancel order` 查询均值 | 1.166 ms（未命中） | 0.236 ms |
| `StopBeforeCreate` | 1.105 ms | 0.348 ms |
| `缓存` | 1.041 ms | 1.128 ms |
| `上下文回滚` | 1.066 ms | 0.122 ms |
| `Error: "EPIPE" [errno=32] %_` | 1.009 ms | 0.500 ms |

未共享时同一组查询命中 0/5。语料中英文原句是 `order was cancelled`。正文按约 4 KiB 切分，块间重叠 299 个字符。Porter 词干和 trigram 子串各按 BM25 排序，用 RRF 合并并按原文去重。少于 3 个字符时直接匹配原文，保留两字中文的召回。命中偏移从原文开头按 Unicode 码点计算。

可用下列命令复验空库、字面匹配和双索引的召回，对照同一数据库上的两条查询路径，并测量当前版写入。表中的旧版建库成本来自替换检索前的基线。自动测试不调用外部模型。

```sh
CGO_ENABLED=0 go test -count=1 -v ./internal/store -run '^TestContextComparisonCorpus$'
CGO_ENABLED=0 go test -run '^$' ./internal/store -bench '^BenchmarkContextSearchCorpus$' -benchtime=100x
CGO_ENABLED=0 go test -run '^$' ./internal/store -bench '^BenchmarkContextIngestCorpus$' -benchtime=10x
```


## 截断后还能拿到什么

以下宿主行为记录于 2026-12-15。在合成项目中，让各宿主通过原生 Shell 工具输出含首、中、尾标记的长文本。逐次核对事件、宿主原件和 SQLite 正文。下表只描述实测版本的命令结果。文件片段、MCP 和其他工具不会触发自动读盘。

| 宿主 | 截断时的证据 | Worker 能检索到什么 |
| --- | --- | --- |
| [agy 1.5.31](https://antigravity.google/docs/hooks/) | `PostToolUse` 返回首尾、缺口字节数、会话目录和步骤号 | 从当前根会话和步骤推导固定的 `output.txt`，校验目录、通知、长度、首尾及退出状态。实测恢复 200,371 字节的宿主正文，失败时标 `middle` |
| [Codex 0.177.4](https://developers.openai.com/codex/hooks/) | Bash 的 `tool_response` 已删去中段，未见可核验的原件引用 | 保留首尾及宿主截断标记，实测 4,110 字节，缺 `middle` |
| [OpenCode 1.19.6](https://github.com/anomalyco/opencode/blob/v1.19.6/packages/opencode/src/tool/shell.ts#L450-L551) | `tool.execute.after` 有 `metadata.truncated` 和 `outputPath`，但文件跨会话共用目录，且可能已被截短。290,480 字节的样本只保存了 262,144 字节，另一个 140,080 字节样本只保存了 131,072 字节 | 不读该路径。保留已交付的 Bash 片段，标 `head_and_possibly_tail`，即缺开头且结尾也可能不全 |
| [Pi 1.10.0](https://github.com/earendil-works/pi/blob/v1.10.0/packages/coding-agent/src/core/tools/bash.ts#L409-L436) | `tool_result` 的展示文本只有尾部，`structuredContent.output` 可另带未截断结果 | 核对未截断声明、退出码、`totalBytes` 和可见尾部，实测 Bash 恢复 162,187 字节。保留预览时标 `head`。不读 Pi 临时文件 |
| [Claude Code 2.1.309](https://code.claude.com/docs/en/hooks#posttooluse) | 成功的 Bash 调用给出 30,000 字节前缀和 `persistedOutputPath`、`persistedOutputSize`。实测失败事件只有缩短的错误文本 | 校验当前项目、会话、文件名、长度和整个前缀，实测恢复 198,091 字节。未恢复时标 `tail`。失败样本保留退出码和错误预览，标 `middle_and_possibly_tail` |

`completeness=full` 表示宿主交付的文本完整。宿主可能已转换换行或终端格式，无法保证与原程序的字节流相同。恢复来源 `recovered_from` 为 `structured` 或 `host_file`。`range` 表示请求的文件范围，`preview` 表示宿主只给了片段，`truncated` 表示 Swarx 还需按上限截短。检索和按 ID 展开都返回已知的 `missing` 部位，无法定位时为 `unknown`。翻页只能展开已保存的内容。

只在 `--scope tools` 下尝试恢复。daemon 在有效任务、轮次、项目和前台会话内核对原生事件。只接受由可信主目录及宿主固定布局限定的文件。逐层检查所有者和写权限，拒绝链接、非常规文件、旧文件、超限或读取期间变化的文件。结果中的链接不能指定读取目标。来源校验失败或剩余配额只够存预览时保留可用预览。正文或命令命中敏感信息过滤规则时整条跳过。过滤可能漏检，请仅共享获准发给成员模型的材料。

## 客户端接入与检索实测

五端钩子默认在运行时从宿主的 `PATH` 查找 `swarx`。请确认宿主能找到已安装的 CLI，前台 Shell 能连接本地 daemon。只有显式指定 `--binary PATH` 才会将绝对路径写入项目配置。此类本机配置请勿提交到共享仓库。

升级时在项目根目录重新运行对应的 `--install`。旧配置指向当前执行安装的二进制且内容未改动时，会自动迁移到默认方式。指向其他路径的配置会保留。如需迁移，用原来的 `--binary PATH` 配合 `--remove` 移除，再按默认方式安装。手工编辑过的钩子需先检查差异。安装后按宿主要求重新加载扩展或确认信任，Codex 可通过 `/hooks` 检查配置。

在 2026-12-15 的接入测试中，五个客户端各自经 `swarx spawn` 完成过一次跨会话检索。agy 通过 `agy acp --stdio`，Codex 通过 `codex-acp`，OpenCode 通过 `opencode acp`，Pi 通过 `pi --mode rpc`，Claude Code 通过 `claude-code-acp`。现版五端均支持预设、直接指定模型和同端复用，受有效允许列表约束。后台检索与上表的前台截断验证分开进行，未遍历全部 25 种配对。OpenCode 1.19.6 的 [ACP 入口](https://github.com/anomalyco/opencode/blob/v1.19.6/packages/opencode/src/cli/cmd/acp.ts#L17-L27) 还需能直连本地服务，启动时只给子进程补齐回环地址的代理例外。

**盲测。** agy 在一次独立调用中运行随机命名的程序。程序只运行一次，输出 24 位随机十六进制诊断。关闭采集、确认当前任务只有一条记录、删除程序，再转交测试负责人。Pi 和 OpenCode 在两次明确派工中分别返回了末 8 位和前 8 位。二者在回答前都调用了检索。首次 Pi 回报正确后上游返回 429，导致该轮失败。重启隔离 daemon 后，另一个 Pi 成员找回此前未公布的中间 8 位，正常结束。任务要求只允许用证据和协作工具，没有把查询词、调用 ID、正文或偏移给模型。这验证了受约束任务里的主动查找，未限制可用工具时的调查结果见[三组检索对照](#三组检索对照)。

**耗时。** 在带 Git 目录的合成项目里，各投递 32 次 1 KiB 命令结果。计时包括启动 CLI、读取 stdin、与本地 daemon 通信及返回。开启采集时中位数 16.3 ms，P95 为 28.4 ms，32 条均存入。停采时中位数 7.5 ms，P95 为 8.4 ms，记录数不变。该样本不包含模型网络延迟，不能据此推断节省的 Token 数或与单 Agent 的性能差距。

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
| C10 大结果 | 完整结果可搜中段，预览只搜可见部分 | 6 份 1 MiB 合成正文经 CLI、HTTP 和 SQLite 逐字核对。五端截断边界见[实机结果](#截断后还能拿到什么) |

**补全大日志。** 在开启共享期间，对已获准且确实存在的项目文件用 `swarx context import --task TASK --path ./report.log`。Swarx 不会自行读取预览中的文件链接。若宿主已丢弃中段且没有保存原件，无法恢复。每轮最多 256 条、8 MiB，完整单条上限 1 MiB，每次搜索最多返回 3 条短片段。

**边界。** 只共享前台向本轮成员开放的材料。成员之间不转发彼此的结果。宿主可能在该 Hook 之前或之后替换工具结果。agy 有启用步和根会话校验，其他四端按原生会话和送达时的有效绑定归属。已经排队的旧绑定请求会被拒绝。若宿主缺少启动步或子会话标识，换绑前应先等未完成的工具结束。清理无法撤回已进入模型对话或服务方的副本。

## 自动复验

```sh
CGO_ENABLED=0 go test -count=1 ./internal/evidence ./internal/store ./internal/daemon ./cmd/swarx -run 'Context|ToolsCoverage|HostTool|WalkImport|Output|Preview|AgyRecovers'
CGO_ENABLED=0 go test -count=1 ./tests/e2e -run '^TestE2EContext'
```

[跨客户端测试](../tests/e2e/context_e2e_test.go)用真实 CLI、daemon、SQLite 和 Worker MCP，配合合成 agy 事件及 Pi、OpenCode 协议夹具。两条路径先按来源查找，再用固定前缀查正文，通过返回的 ID 和字符偏移展开。查询期间独立核对 Board 序号和各成员游标。实机验证与该自动测试分别记录。

[会话测试](../internal/daemon/context_test.go)同时检查成员收到的提示、工具配置与实际检索权限，覆盖重试、跨模型切换、恢复失败、重启和无授权路径。[原件校验测试](../internal/evidence/output_test.go)覆盖伪造通知、错配会话、链接、超限以及仅在缺失段出现的敏感内容。
