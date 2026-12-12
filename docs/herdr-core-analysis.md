# Herdr Core 的终端与协作机制

Herdr 把伪终端交给独立的 holder。控制进程正常重启时，终端里的程序可以继续运行。本文以 2026 年 12 月 3 日的 Herdr 源码 `81a2cb6` 为分析基线，实测使用单独发布的 macOS arm64 版 `0.1.23`。[Herdr 源码快照][h-tree] · [Herdr 发布版本][h-release]

## 关闭窗口、重启服务和重启机器，各能留住什么

Herdr 把一个终端分给三个角色。**holder** 是程序的父进程，持有伪终端（PTY），负责读写、调整尺寸和回收进程。**Core** 可以更换，它解析终端输出、维护屏幕与程序状态，通过本地 API 接待客户端。**查看端** 可以是交互终端、Herdr 桌面应用或第三方工具。普通控制请求用 JSON-RPC，附着后通过独立的二进制通道传输终端字节。Core 用 Ghostty 维护终端状态，界面布局属于客户端。[holder][h-holder] · [运行时与屏幕恢复][h-adopt] · [API 和终端流][h-stream] · [Herdr 产品说明][h-site]

| 用户遇到的情况 | Herdr Core |
| --- | --- |
| 关掉窗口，再从另一入口打开 | 重新 attach，先取当前画面，再接实时输出。 |
| 控制服务正常重启 | holder 继续持有 PTY，新 Core 接管。计划交接时用屏幕快照和后续输出衔接。升级可让旧 holder 照看旧终端，新终端使用新 holder。 |
| 控制服务意外崩溃 | holder 若仍在，程序可继续。缺少可衔接的快照时，Core 依靠每个终端最多 1 MiB 的原始输出尾部重建画面，可标为 `inexact`。 |
| holder 丢失或机器重启 | 原进程结束。启用 `--keep` 的终端可按程序登记的 OSC 7577 指令启动新进程，否则回到 Shell。普通退出或显式结束有自己的终态。 |

终端进程和 PTY 都保留时，用户有机会接着输入尚未发送的草稿。Core 意外退出后，即使程序 PID 保住，重建的可见画面仍可能不完整。[Herdr 正常与异常交接测试][h-restart-test] · [旧 holder 排空][h-drain] · [程序恢复选择][h-keep]

## 从派工到完工，两套系统分别能证明什么

**Herdr 用终端地址组织协作。** 在托管终端内启动 helper，默认会形成父子关系。父端用 `hc run` 派活，子端通过 `hc send` 回报，父端用 `hc wait` 等待并用 `hc read` 读取输出。子终端默认随父终端退出，可显式选择独立存活。模板把启动命令、角色说明和首条任务放在一起。Core 默认等程序首次上报状态后才输入首条消息，超时会报告首条消息未送出，留给人处理可能出现的信任提示。一个新的交互程序即使没有专用驱动，也可以先作为普通终端使用。[父子终端][h-family] · [模板投递实现][h-template] · [模板首条消息回归][h-template-test]

**Herdr 分别记录终端是否存活、程序自报状态和回合变化。** 程序可以用终端控制序列 OSC 7501 上报 `working`、`blocked`、`done` 等状态。普通程序没有上报时，状态留空。根记录和子项分开，根记录离开 `working` 才推进回合计数。直接发送走 PTY，返回结果描述 Core 观察到的进展。上游测试让程序延迟处理消息。`send --wait` 已经返回 `not_started`，程序稍晚仍处理了原来的消息，随后报 `done`。如果调度器据此自动重发，就有重复执行的可能。[状态模型][h-status] · [发送时序回归][h-send-test]

**Swarx 用任务、收件人和具体交付物组织协作。** 一个 Herdr 模板可以表达“用什么命令启动审阅者”，Swarx 的成员预设还要回答“当前项目和任务授权调用哪个驱动、模型和思考档位”。派工之后，消息板保存有序帖子和各成员的已读、已处理位置。正常结单会检查活跃或阻塞的成员、未交付分工与未解决的送验。配置独立验证员时，验收可以绑定送验楼层和版本。没有专属验证员且交给负责人的送验，可以由负责人显式接受。对于按需隔离的 Git 工作树，还要检查版本和合入授权。[成员预设][s-profiles] · [消息与成员游标][s-cursor] · [负责人检查][s-owner] · [结单条件][s-complete] · [工作树合入][s-merge]

以仓库里的 **CSV 导出修复** 为例，两者差别出现在第一版修复之后。Herdr 可以启动作者和审阅者，让他们互传复现步骤、测试日志和提交编号。把“审阅结论只对这个版本有效”写成产品承诺，则需要上层保存、检查这层关系。Swarx 的端到端用例已经让验证员从送验帖找到工作树，运行测试，因 CSV 转义错误打回，再唤醒原作者的同一会话，产生第二个提交。另一条回归覆盖更容易误判的情况。同一个 SHA 先通过、后打回，即使负责人已获合入授权，主仓 HEAD 也保持原值。Herdr 确实提供带版本的通用 JSON 文档存储，上层可以自行实现这些约束，Core 对文档内容没有业务解释。[验证员的取证与复测][s-csv] · [原作者会话与两个提交][s-csv-return] · [旧通过记录失效][s-verdict] · [Herdr 版本化文档][h-docs]

## 只读旁观、事件恢复与远端终端

Herdr 的旁观端没有输入权和尺寸决定权。多个交互端可共同写入，最近活跃者决定终端网格。慢查看端积压超过 4 MiB 时，Core 发一次新的画面来替代积压。事件订阅序号随 Core 进程重置，过慢或重连的订阅者用快照重新同步。[Herdr 附着与流控][h-stream] · [事件缺口][h-events]

Herdr 安装到 Agent 的 Skill 引导它执行 `hc --skill`，操作手册随当前二进制提供。面向程序的 `hc schema` 从 Rust 类型生成，并与上一发布版的 OpenRPC 描述比对。[Herdr 手册入口测试][h-skill] · [API 兼容约定][h-schema]

本地 Core 可经 SSH 运行 `hc connect`，把远端终端汇入同一列表，返回类似 `box/t3` 的地址。程序、文件及终端历史归执行机器，远端使用本机的模板。用于恢复的保留终端可以沿用一个地址启动新的进程，因此终端地址本身无法标识某次进程实例。Herdr 采用 Apache-2.0 许可，提供 Linux、macOS 和 Windows 构建。[机器与地址][h-machines] · [远端模板][h-template-remote] · [Herdr 终端记录][h-record] · [发行与许可][h-site]

Herdr 的本地 API 面向受信的同一系统账户，连接者可按该账户权限运行命令、读写文件和控制终端。SSH 承担远端认证和传输保护。[Herdr 信任模型][h-trust]

## 实测和复核

**Herdr 发布版，macOS arm64。** 实验使用校验过官方 SHA-256 的 `hc 0.1.23`、独立的 `HC_SESSION` 和临时 XDG 状态、配置、socket 目录。一个 Shell 输出自己的 PID 并上报 `working`。执行 `hc server restart` 后，让原脚本继续，打印 PID 并上报 `done`，最后让它以退出码 `7` 结束。观测值如下。[官方发布清单][h-manifest]

| 观察 | 本次结果 |
| --- | --- |
| 重启前后 | Core PID 从 `22822` 变为 `22840`。同一终端 `t1` 的程序 PID 两次都是 `22828`，读回有 `before 22828` 和 `after 22828` 两行。 |
| 程序上报完成时 | 同时观测到终端 `live`、程序状态 `done`、画面 `exact`。 |
| 程序实际退出后 | 原因为 `exited`，退出码为 `7`，程序状态为空。 |

复现输入为以下 `probe.sh`。在空的临时目录中，将 `XDG_STATE_HOME`、`XDG_CONFIG_HOME` 和 `XDG_RUNTIME_DIR` 分别指向私有子目录，设置 `HC_SESSION=sxlab` 并清除自定义的 `HC_SOCKET`。从该目录执行 `hc server start` 和 `hc run --bg --name probe --cwd "$PWD" /bin/sh "$PWD/probe.sh"`。用 `hc --json get probe` 看到 `working` 后执行 `hc server restart`、`touch continue`。再次查询并读取 `hc read probe --lines 50`，再执行 `touch finish`，查询退出码，最后用 `hc server stop` 结束实验会话。

```sh
printf 'before %s\n' "$$"
printf '\033]7501;state=working:app=probe\007'
while [ ! -f continue ]; do sleep 0.1; done
printf 'after %s\n' "$$"
printf '\033]7501;state=done:app=probe\007'
while [ ! -f finish ]; do sleep 0.1; done
exit 7
```

复核同 PID 与画面交接可在上述 Herdr 源码、配置好其 Rust、Zig 和 Ghostty 子模块后运行以下上游用例。异常崩溃、主机重启、跨机和 Windows 部分依据实现与上游测试阅读，本次实机实验只覆盖 macOS 单机计划重启。[构建要求][h-build] · [计划重启测试][h-restart-test]

```sh
cargo test --locked -p herdr-core --test m1 planned_restart_restores_the_exact_screen -- --exact
```

**Swarx 协作回归。** 对照实验在本地 Swarx `a676713` 版本运行，覆盖 CSV 修复、后续打回使旧验证失效，以及负责人迁移后拒绝旧入口。CSV 用例用脚本化 ACP 成员驱动真实 MCP、Git 工作树和样本测试。本次实验没有测量真实模型的修复质量或两套系统的相对性能。[CSV 端到端测试][s-fixture] · [合入回归][s-verdict] · [负责人接管][s-owner-test]

```sh
CGO_ENABLED=0 go test -count=1 -run '^(TestE2ECSVExportFullLifecycleAndSafeMerge|TestDaemonLatestVerificationControlsLeadMerge|TestLeadHandoffFencesDispatchAndSurvivesRestart)$' ./tests/e2e ./internal/daemon
```

## 会影响判断的文档差异

下列“当前行为”均按固定版本的实现判断。

| 文档中的表述 | 当前行为与依据 |
| --- | --- |
| Herdr 的 README 和部分 API 说明将 `--keep` 丢失程序后的行为概括为启动 Shell。 | 符合条件的 OSC 7577 恢复登记优先，Shell 是回退。两者都会启动新进程。[README][h-keep-doc] · [API 说明][h-keep-schema] · [实现][h-keep] |
| Herdr 的模板指南写首条状态默认等 30 秒。 | 本次源码默认 60 秒，可通过 `HC_READY_MS` 覆盖。[模板指南][h-template-doc] · [超时实现][h-template] |

[h-tree]: https://github.com/herdrdev/herdr-core/tree/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543
[h-release]: https://github.com/herdrdev/herdr-core/tree/v0.1.23
[h-manifest]: https://releases.herdr.dev/core/0.1.23/manifest.json
[h-site]: https://herdr.dev/core/
[h-build]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/README.md#L176-L190
[h-holder]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/holder.rs#L1-L24
[h-adopt]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/runtime.rs#L514-L604
[h-drain]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/runtime.rs#L408-L450
[h-stream]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/schema/README.md#L40-L108
[h-restart-test]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/tests/m1.rs#L311-L351
[h-keep]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/kept.rs#L97-L127
[h-keep-doc]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/README.md#L58-L72
[h-keep-schema]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/schema/README.md#L150-L165
[h-family]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/README.md#L113-L136
[h-template]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/templates.rs#L127-L193
[h-template-test]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/tests/m7.rs#L375-L414
[h-template-doc]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/docs/templates.md#L62-L69
[h-template-remote]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/docs/templates.md#L83-L88
[h-status]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/status.rs#L12-L135
[h-send-test]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/tests/m5.rs#L179-L195
[h-docs]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/schema/README.md#L181-L195
[h-events]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/schema/README.md#L173-L179
[h-schema]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/schema/README.md#L1-L26
[h-skill]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/tests/skill.rs#L1-L13
[h-record]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/terminals.rs#L13-L37
[h-machines]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/docs/machines.md#L111-L129
[h-trust]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/docs/security.md#L1-L56
[s-profiles]: ../internal/profile/profile.go
[s-cursor]: ../internal/store/board_permissions.go
[s-owner]: ../internal/daemon/lead_owner.go#L23
[s-complete]: ../internal/swarm/completion.go#L273
[s-merge]: ../internal/worktree/worktree.go
[s-csv]: ../tests/e2e/csv_export_e2e_test.go#L722
[s-csv-return]: ../tests/e2e/csv_export_e2e_test.go#L875
[s-fixture]: ../tests/e2e/csv_export_e2e_test.go#L599
[s-verdict]: ../internal/daemon/verification_merge_test.go#L54
[s-owner-test]: ../internal/daemon/lead_owner_test.go#L13
