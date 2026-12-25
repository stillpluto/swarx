# Swarx

[English](README.md)

**让不同厂商的编码智能体在同一个任务里协作。** 可通过 Antigravity CLI、Codex、Claude Code、Pi 或 OpenCode 发起协作。你可以让一个智能体改代码，请另一个验证。验证员报告失败时，Swarx 会把失败证据发回原作者，让它继续修复。

比如，在 Antigravity CLI 里发出这条请求。

> /swarx 让 Codex 修复 CSV 导出问题，再派一个独立的 Antigravity 成员测试姓名中含逗号和双引号的情况。如果测试失败，把用例发回 Codex，修完后重新验证。最后由我合入。

Swarx 按需启动本地守护进程来协调任务。每轮任务都有一块消息板，记录有编号的分工、交付、裁决以及每次验收对应的代码版本。你可以在原对话里跟进，也可以用命令行查看。每个智能体仍使用各自厂商的账号、权限和额度。

只有前台负责人向你提问。后台成员遇到业务取舍时先交给负责人。修改、提交、合入和推送的授权均留在原对话中。驱动权限回调立即应答，并保留[防误操作规则](docs/policy.md)。

## 在终端直接组队

[从源码安装](#源码安装与更新)后，在项目目录运行 `swarx team`。输入目标，选择审查或修改，检查分工后启动。也可以选择当前项目的未结任务继续跟进。只要有已登录的本地后台驱动，就无需先接入前台客户端。Git 项目需要至少一个提交。如果旧后台还在运行，请等在途任务结束后再用新版程序重启。

```sh
swarx team --agent codex --dry-run "检查 CSV 导出是否能处理带引号的姓名"
swarx team --agent codex "检查 CSV 导出是否能处理带引号的姓名"
swarx team --agent codex --fix "修复 CSV 导出。姓名含逗号、引号或换行时，读回的值必须与原值相同"
```

- **审查**默认让一名成员追踪代码和调用方，另一名从用户入口复现。两人共用文件，看不到对方的审查帖。只读范围通过任务指令下达，由可信本地成员遵循。
- **修改**要显式加 `--fix`。一名成员直接修改当前目录，另一名按送验版本独立检查。若其他任务正在使用该目录写入，请先完成原任务或改用另一工作树。失败用例自动发回原作者返工。不会自动提交、合入或结单。
- **选成员**可以用 `--profile <预设>` 指定两人共用的预设，用 `--reviewer <预设>` 单独指定第二位审查者或验收者。使用 `self` 时，省略模型沿用驱动默认值，支持读取前台回合的客户端可传 `--foreground-model current`。五端均支持默认 `self` 和模型扫描。要锁定特定模型，在预设中填写完整模型 ID。预览只检查本地配置和驱动路径，启动时才确认模型是否可用。
- **跟进**会低频刷新服务端任务快照。按 Ctrl+C 离开只会停止跟随。任意前台会话可用 `swarx team --task <id>` 继续查看。后台启动用 `--detach`，脚本用 `swarx --json team --task <id>` 读取一次当前状态。澄清问题在原对话处理。

新任务默认由负责人决定是否验收。收齐未配对交付即可结单，未验收的交付不能合入。修改原任务用 `swarx post --task ID --kind revision --assignment-seq N --body "补查空输入"`。已派验的工作和升级前的任务保留原有验收要求。

## 四种协作场景

| 目标 | 组队方式 |
| --- | --- |
| 并行分工 | 开放消息板（`isolated=false`），自动工作树。首位写入者可使用空闲的共享目录。已有任务占用时，新写入者进入独立分支。 |
| 三个模型并发跑马 | `isolated=true`、`worktree_mode=on`。全部从同一提交开始。验收胜者，裁决弃用落选者并保留其文件和分支。 |
| 修复与验收 | `worktree_mode=off`，一名修改者配一名验证员。失败自动打回原作者，返工后用新交付编号复验。 |
| 独立盲审与讨论 | 首轮隔离且只读，次轮显式重开，仅讨论负责人转发的分歧。 |

默认轮次的消息板全员可读。独立轮次只展示成员本人的消息、派工、负责人回复、配对送验及相关裁决。用 `to`（CLI 为 `post --to`）显式通知收件人。

## 快速上手

### 让智能体帮你安装

在能访问网页、运行本地命令的客户端里，复制下面这段话。按需替换发起方和审查方。

```text
请按 https://github.com/stillpluto/swarx/blob/main/INSTALL.md 帮我安装 Swarx。
我想在 Codex 里请 Antigravity 审查代码。先预览需要安装的软件和配置改动，
等我确认后再操作。最后检查能否列出 Antigravity 的模型，先不要派工。
```

**只装了桌面版？** [首次接入指南](INSTALL.md)会引导智能体检查缺少的命令。接入 Codex 需要 `codex`，后台的 Antigravity 需要 `agy`。Swarx 会启动新的后台会话。安装完成后，重新打开 Codex，输入 `$swarx 请 Antigravity 只读审查未提交的改动。`

### 手动安装

先确认终端能找到 [Codex CLI](https://developers.openai.com/codex/cli/) 的 `codex` 和 [Antigravity CLI](https://antigravity.google/docs/getting-started/) 的 `agy`，并登录对应账号。

#### 1. 安装 Swarx 并接入 Codex

支持 macOS 和 Linux（glibc）的 x86-64 和 ARM64 系统。首次安装时，脚本下载最新稳定版，核对 SHA-256 摘要，再将程序安装到当前用户的主目录。

```sh
installer=$(mktemp) &&
  curl -fsSL https://raw.githubusercontent.com/stillpluto/swarx/main/scripts/install-cli.sh -o "$installer" &&
  sh "$installer" --connect codex agy &&
  rm -f "$installer"
```

想先预览改动，可在 `--connect codex agy` 后加上 `--dry-run`。脚本会复用已有的 Swarx。如果提示找不到刚安装的命令，先执行 `export PATH="$HOME/.local/bin:$PATH"`。

在项目目录确认获准使用的服务范围后再查询模型。确认 `Models for agy` 下列出了模型。如果提示需要登录，运行 [`agy acp --login`](https://antigravity.google/docs/cli/acp/) 后重试。

```sh
swarx models --refresh
```

#### 2. 请另一个智能体复核

在有未提交改动的 Git 仓库中，重新打开 Codex 并新建对话。请选择允许这两家模型服务访问的代码。

> $swarx 请 Antigravity 只读审查我尚未提交的改动，不要修改文件。你再对照代码逐项核实。只报告能复现的问题，附上文件路径和行号。如果没有发现问题，告诉我检查了什么。

审查结果会回到原对话。想看两者如何交接，可以在另一个终端运行 `swarx status`，找到任务 ID，再运行 `swarx board --task <id>`，查看谁做了审查、提交了哪些证据。

### 查看当前任务

运行 `swarx view --task <任务ID>`，主动打开浏览器中的[任务观察页](web/README.md)，查看分工、阻塞和验收结果。点「All tasks」可切换到同一守护进程下的其他任务。结束命令即可关闭观察服务。创建和重开任务不会弹出浏览器。

## 从其他客户端发起任务

只需为**发起任务的客户端**运行对应的接入命令，完成后重新打开客户端。仅用于后台执行的客户端可以跳过这一步。

| 发起任务的客户端 | 接入命令 | 示例请求 |
| --- | --- | --- |
| Antigravity CLI | `swarx setup agy` | `/swarx 请 Codex 审查我的改动。` |
| Codex | `swarx setup codex` | `$swarx 请 Antigravity 复现这个失败用例。` |
| Claude Code | `swarx setup claude` | `/swarx 请 Codex 追查这个错误的来源。` |

接入命令会链接 Swarx 技能。接入 Codex 时还会注册全局 MCP 服务。v0.1.0 在接入 Codex 和 Claude Code 时，默认还会安装会话启动钩子。运行 `swarx setup --help` 可查看当前版本的选项。

agy、Codex、OpenCode、Pi 和 Claude Code 都可以通过项目钩子[共享工具结果](skills/swarx/references/task-context.md)。按任务轮次开启后，成员可按需查询命令输出、文件片段和导入的文本。停止采集后仍可查阅本轮记录。详见[五端实测、接入步骤与限制](docs/context-results.md)。

五端也均可从终端通过 `swarx team --agent <客户端>` 发起协作。以上接入命令覆盖三种已提供自动接入的前台客户端。Pi 和 OpenCode 可使用 CLI，或在各自客户端手动配置 stdio MCP 入口（`swarx mcp --mode lead --lead-agent pi` 或 `swarx mcp --mode lead --lead-agent opencode`）。

后台成员使用独立驱动：Antigravity 使用 `agy acp`，Codex 使用 [`codex-acp`](https://github.com/agentclientprotocol/codex-acp)，Claude 使用 `claude-code-acp`，Pi 使用 `pi`，OpenCode 使用 `opencode acp`。`npx` 可以作为启动 Codex 的备用方式，查询模型仍需要本地 `codex-acp`。用 `swarx doctor --json` 检查安装情况，获授权后在项目目录运行 `swarx models` 查看模型。项目及任务预设白名单仍限制扫描和派工。

## 修复没有通过验收时会发生什么？

仓库的 [CSV 导出端到端测试](tests/e2e/csv_export_e2e_test.go) 用脚本模拟智能体的操作，在真实的 Git 仓库中运行测试，覆盖以下过程。

1. **送验。** 作者修复订单为空时多导出一行的问题并交付。共享 Git 工作区以覆盖当前暂存、未暂存及未忽略文件的 Git 树 ID 绑定版本。
2. **打回。** 验证员在送验版本运行测试，发现姓名含特殊字符时仍有错误。失败用例回到原作者。
3. **复验。** 作者改用 CSV 写入器，提交新编号的交付。验证员检查新版本并记录 `pass` 或 `fail`，旧编号的裁决无法通过已被替代的交付。
4. **按授权合入。** 独立工作树可用未提交的 Git 树快照送验。获授权提交后，需重新送验该提交才能合入。合入前明确目标分支、已验提交及工作区状态，仅支持快进。合入失败或裁决弃用候选时均保留分支和工作树。验收通过后可以暂不合入。

非 Git 工作区支持调查、人工验收及测试结论，不提供自动版本检测或分支合入。

## 查看积压和恢复任务

用 `swarx status --overview --workspace .` 查看开放任务、下一步及最近五个归档。使用 `swarx status --phase interrupted` 查找中断的任务，使用 `swarx status --phase ready_to_complete` 查找待结单的任务。即使所有成员都已停止，已有交付仍可验收。

`swarx status --stale` 列出至少 24 小时无人执行且无新活动的开放任务。连续 7 天无活动且无人执行的任务会自动归档。也可以用 `swarx archive --task ID` 主动归档。通过 `swarx status --status archived` 查看归档，再用 `swarx restore --task ID` 回到原轮次。恢复后按需答复问题或重试成员。归档释放共享目录写入名额，保留交付、文件和分支。恢复时若目录已被其他任务占用，原任务保持归档。

如果已有交付满足目标，可用 `swarx complete --task ID --discard-assignments 1,3 --summary "其他交付已覆盖这两项"` 同时撤下指定的缺交指派。仅限非运行、未交付且未绑定验收的普通指派。结单失败时，所有指派保持原状。

## 查看和清理独立工作树

`swarx worktrees list` 列出各任务历轮保留的独立工作树、分支、文件大小和保护原因。未登记的旧目录默认只汇总，需单独使用 `--orphans` 预览和处理。文件大小不含共享 Git 历史，实际释放空间可能不同。

先运行 `swarx worktrees cleanup --task ID` 预览，可再加 `--worker WORKER_ID` 缩小范围。确认后加 `--apply` 才会移除目录。默认仅清理已结束轮次中干净、已合入任务原分支并且无人使用的工作树，保留分支。任务重开后可清理已完成的旧轮次。归档任务的当前轮仍受保护。

## 源码安装与更新

如需使用当前开发版，请安装 [go.mod](go.mod) 指定的 Go 版本，再从源码安装。

```sh
git clone https://github.com/stillpluto/swarx.git
cd swarx
./install.sh
```

当前开发版使用 v2 协议，并在状态目录创建独立的 `state-v2.db`。请在旧版任务结束后再更新，原 `state.db` 保留且不自动迁移。源码安装会链接仓库中的技能文件，请保留克隆目录。要单独安装或更新预编译版，去掉上面安装命令中的 `--connect codex agy`。要指定[发布版本](https://github.com/stillpluto/swarx/releases)，将 `--connect codex agy` 替换为稳定版标签，例如 `sh "$installer" v0.2.0`。用 `command -v swarx` 核对当前使用的程序路径。接入 Codex 时若提示 MCP 注册冲突，原配置会保留，可用 `codex mcp get swarx` 查看。如果 `swarx doctor --json` 显示 `daemon_stale: true`，等在途任务完成后再重启 `swarxd`。

<details>
<summary>维护者 · 打包与发布验收</summary>

在 **Actions → Release → Run workflow** 中输入版本号（如 `v1.2.3`）进行预演。[发布工作流](.github/workflows/release.yml) 在四个运行器上构建，检查包内 CLI、技能接入和守护进程的任务生命周期。预演产物保留一天。推送 `vX.Y.Z` 标签后，四个平台全部通过验收才会发布压缩包、安装脚本、校验清单和版本说明。

在 Apple 芯片的 Mac 上，可以用以下命令复现验收。

```sh
release_dir=$(mktemp -d)
scripts/package-release.sh v0.0.0 "$release_dir"
scripts/verify-release.sh v0.0.0 "$release_dir" darwin-arm64
```

</details>

## 延伸阅读

[设计方案](DESIGN.md) · [授权与防误操作](docs/policy.md) · [智能体操作指南](skills/swarx/references/operations.md) · [早期协作实验](docs/agent-communication.md)
