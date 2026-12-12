# Swarx 审批与权限配置（`policy.yaml`）

Swarx 对驱动转交的每一次权限请求执行规则检查，并按任务审批模式处理需要确认的操作。审计字段 `decided_by` 记录决策来源，包括 `policy_auto`、`always_allow`、`lead_delegated` 和 `user`。

## 配置文件位置与优先级

内置硬拒绝先于所有自定义规则生效。其余请求按项目、全局、内置基线的顺序查找，使用第一条匹配规则。新任务按同样的顺序读取默认值，用户创建任务时显式指定的选项优先。已有任务保留各自的模式。

1. **项目级配置**：`<repo>/.swarx/policy.yaml`
2. **用户全局配置**：`~/.config/swarx/policy.yaml`（设置环境变量 `SWARX_CONFIG_DIR` 时为 `$SWARX_CONFIG_DIR/policy.yaml`）
3. **内置默认基线（Option A）**：未配置时默认 `default_approval_mode: always_allow`、`default_allow_lead_merge: false`

后台成员只向前台负责人提出需要决定的问题。前台通过 `swarm_wait` 或 `swarm_inbox` 接收请求。业务取舍由前台在原对话中向用户询问，再通过 `swarm_reply` 回复成员。权限请求单独处理，前台不能通过 MCP 更改审批模式或代替用户确认不可委托的请求。

查看当前工作区实际生效的默认配置：

```bash
swarx policy show
```

## 顶层配置项

| 字段 | 可选值 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `default_approval_mode` | `manual` \| `lead_delegated` \| `always_allow` | `always_allow` | 新建任务的默认审批模式。 |
| `default_allow_lead_merge` | `true` \| `false` | `false` | 是否默认授权前台负责人自动合入验证通过的独立 worktree 分支。 |
| `history_exclude_paths` | `string[]` | `[]` | 本地原生会话历史索引排除的路径前缀列表。 |
| `rules` | `Rule[]` | `[]` | 自定义权限规则列表，按顺序首次匹配生效。 |

### 三种审批模式对比

- **`always_allow`（默认）** 自动放行可委托的 `ask`，审计来源为 `always_allow`。该模式涵盖所有可委托请求，包括未被其他规则限制的命令。它不改变驱动沙箱或代合入授权。
- **`lead_delegated`** 由前台负责人使用 `swarm_approve` 处理可委托的 `ask`，审计来源为 `lead_delegated`。
- **`manual`** 所有 `ask` 都需用户本人决定。已经判定为 `allow` 或 `deny` 的操作仍直接执行或拒绝。

任何模式下，标记为 `non_delegable` 的待决请求都需本人确认。前台说明操作范围、影响和请求 ID，由用户本人填入 `TASK_ID` 和 `REQUEST_ID` 后执行相应命令。只有相关成员等候，其他成员可继续工作。

```sh
swarx approve --task "$TASK_ID" --id "$REQUEST_ID" --allow
swarx approve --task "$TASK_ID" --id "$REQUEST_ID" --deny
```

## 配置示例

默认模式会放行可委托的普通 Git 推送。要让用户本人决定这类请求，可添加以下规则。内置规则仍然直接拒绝强制推送。

```yaml
rules:
  - id: require-user-for-git-push
    action: command
    command_prefix: "git push"
    verdict: ask
    non_delegable: true
    reason: "git push 涉及远端变更，需要本人确认"
```

若希望由前台审查所有可委托请求，可设置以下默认值。

```yaml
default_approval_mode: lead_delegated
default_allow_lead_merge: false
```

## 自定义 `rules` 字段参考

每条规则可组合以下匹配条件（省略的条件视为不限制）：

| 字段 | 说明 |
| --- | --- |
| `id` | 规则标识，写入审计记录的 `matched_rule`（自动附带 `repo:` 或 `global:` 前缀）。 |
| `action` | 动作类型：`file_read` \| `file_write` \| `command` \| `mcp_tool` \| `*`。匹配 `request_permissions` 等非标准工具时可省略。 |
| `tool` | 工具名精确匹配或 glob（如 `mcp.trusted.*`、`*`、`request_permissions`）。 |
| `command_prefix` | 命令前缀匹配（仅单条干净命令可触发 `allow`，含 `&&`/管道/重定向时不会误放行）。 |
| `command_pattern` | 命令 glob 或正则表达式（以 `re:` 开头，如 `re:^scripts/(test|lint)\.sh\b`）。 |
| `path_prefix` | 解析软链后的真实路径前缀匹配（支持 `~` 与相对工作区路径）。 |
| `path_glob` | 路径 glob 匹配。 |
| `verdict` | 必填：`allow` \| `ask` \| `deny`。 |
| `non_delegable` | 用于 `ask` 规则。设为 `true` 时必须由用户本人审批。 |
| `reason` | 审计与审批请求中的说明文本。 |

## 内置基线与不可绕过底线

- **内置默认放行（Option A 基线）**：工作区/worktree 内的文件读写、后台成员专用 `worker_*` MCP 工具、常见本地构建/测试/lint 命令（`go test/build/vet`、`npm/pnpm/yarn/bun test/build/lint`、`pytest`、`cargo`、`make test/build` 等）与只读命令（`rg`、`ls`、`cat`、`git status/diff/log` 等）。
- **硬性拒绝底线（始终 `deny`，`always_allow` 下也不绕过）**：
  - 访问 `~/.ssh`、`~/.aws`、`~/.gnupg` 等敏感凭据目录（含软链逃逸与重定向）
  - 后台成员调用前台 `swarm_*` 工具（即使 `policy.yaml` 配置了宽泛的 `action: mcp_tool` / `tool: "*"` 放行规则）
  - `git push --force` / `--force-with-lease`、越界或大范围 `rm -rf`、管道直接喂给 shell（如 `curl ... | bash`）、`sudo` / `mkfs` / `dd of=/dev/...` 等高危系统命令
- **Codex 驱动特殊规则**：
  - 第三方 MCP 工具在命中项目或全局 `rules` 时遵从配置；未命中任何规则时要求用户本人审批。
  - `request_permissions`（扩大沙箱权限）在默认和项目级 `.swarx/policy.yaml` 下始终要求用户本人审批（防止外部仓库自行提权）；仅当用户在**本机全局** `~/.config/swarx/policy.yaml` 显式配置 `tool: request_permissions` 且 `verdict: allow`（且未被项目级 `deny` 规则拒绝）时才会自动放行。

## 对已有任务在线切换

`policy.yaml` 的 `default_*` 默认值作用于新创建的任务（`rules` 每次评估时实时读取生效）。用户可以通过 CLI 切换已有任务的审批模式。

```bash
# 切换为持续同意（同时自动放行当前挂起的可委托权限请求）
swarx approve-mode --task "$TASK_ID" always_allow

# 切回前台代批或人工审批
swarx approve-mode --task "$TASK_ID" lead_delegated
swarx approve-mode --task "$TASK_ID" manual
```
