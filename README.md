# Swarx

[简体中文](README.zh-CN.md)

**Give your coding agent a teammate from another provider.** With Antigravity CLI, Codex, Claude Code, Pi, or OpenCode, ask one agent to make a change and another to verify it. If the verifier reports a failure, Swarx sends the evidence back to the original author for another pass.

Here’s an example request in Antigravity CLI.

> /swarx Ask Codex to fix the CSV export bug. Assign a separate Antigravity worker to test names containing commas and quotes. Send any failing case back to Codex, then retest the fix. Leave the merge to me.

Swarx starts a local daemon on demand to coordinate the team. Each task round has a board with numbered assignments, deliveries, and verdicts tied to the version reviewers checked. You can follow the work from your original conversation or the CLI. Each agent still uses its own provider account, permissions, and quota.

Only the foreground lead asks you questions. Workers send decisions to the lead. Authorization for edits, commits, merges and pushes stays in your original conversation. Drivers answer routine permission callbacks immediately, with [basic damage-prevention guardrails](docs/policy.md).

## Start a team in the terminal

With a [source build](#install-from-source-or-update) and a signed-in local driver, run `swarx team` in the project directory. Enter a goal, choose a workflow and confirm the roles, or pick an open task to follow. No foreground client integration is required. Git projects need an initial commit. If an older daemon is running, finish any active tasks and restart it with the updated binary before using team launch.

```sh
swarx team --agent codex --dry-run "Check CSV exports with quoted names"
swarx team --agent codex "Check CSV exports with quoted names"
swarx team --agent codex --fix "Fix CSV exports. Names with commas, quotes and newlines must round-trip."
```

- **Review** is the default. One member traces the code and its callers. Another tests the user-facing path. They share files but cannot read each other's reports. Read-only scope is an explicit instruction to the trusted local workers.
- **Fix** requires `--fix`. One member edits the current directory. If another task is using it for edits, finish that task or choose a different worktree. A separate verifier checks each submission and sends failures back for rework. The launcher never commits, merges or closes a task automatically.
- **Selection** uses `--profile <preset>` for both members and an optional `--reviewer <preset>` for the second reviewer or verifier. Synthesized `self` uses driver defaults unless you supply a model. Use `--foreground-model current` in supported clients to inherit the active model. All five drivers support synthesized `self` and direct model discovery. Set the full model ID in that profile to pin the model. Preview checks configuration and executable availability. Model availability, login and quota are checked at launch.
- **Follow** shows the current server snapshot and refreshes it as work progresses. Ctrl+C detaches. Resume with `swarx team --task <id>` from any foreground conversation. Use `--detach` for background work or `swarx --json team --task <id>` for a single report. Handle questions in the original conversation.

On new tasks, the lead can close after collecting unpaired submissions. Verification is optional unless assigned. Unverified work has no merge approval. Request changes with `swarx post --task ID --kind revision --assignment-seq N --body "Check empty inputs"`. Older tasks retain their verdict requirements.

## Four collaboration workflows

| Goal | How to organize the task |
| --- | --- |
| Parallel implementation | Shared board (`isolated=false`), automatic worktrees. The first writer shares an available checkout. If this or another task already has a writer there, new writers get separate branches. |
| Compare three independent implementations | `isolated=true`, `worktree_mode=on`. All candidates start at the same commit. Accept the selected delivery, discard the others while preserving their branches and files. |
| Fix and verify | `worktree_mode=off`, one writer paired with a verifier. A failed delivery goes back to its author and a fresh delivery needs a fresh verdict. |
| Independent reviews and discussion | Start a read-only isolated round, then explicitly reopen for discussion of the findings forwarded by the lead. |

For a required branch name, set `branch_name` in `swarm_spawn` or add `--branch-name pluto/feat/export` to `swarx spawn`. Use a new local branch. In `auto` mode this creates a dedicated Git worktree. Override `off` with `--worktree on`. Keep the assigned path and branch through submission and verification.

To find unfinished work, run `swarx status --overview --workspace .` or pass the absolute workspace root as `workspace_path` to `swarm_status`. Inspect the reported task ID before resolving a checkout conflict.

The default board is readable by the whole round. An isolated round exposes each worker's own messages, assigned work, lead replies, paired deliveries and verdicts. Address a message with `to` (CLI `post --to`) to notify members deliberately.

## Quick start

### Install with your agent

Paste this into a client that can read web pages and run local commands. Swap the two clients if you want to start from Antigravity CLI.

```text
Follow https://github.com/stillpluto/swarx/blob/main/INSTALL.md to set up Swarx.
I want to ask Antigravity to review code from Codex. Show me the installation
plan and configuration changes first. Wait for my approval, then set up Swarx
and check that it can list Antigravity models. Don't send a task yet.
```

**Only have the desktop apps?** The [setup guide](INSTALL.md) walks your agent through checking for missing commands. Codex setup needs `codex`, and Antigravity runs in a new background session using `agy`. After setup, reopen Codex and try `$swarx Ask Antigravity to review my uncommitted changes without editing files.`

### Install manually

Make sure [Codex CLI](https://developers.openai.com/codex/cli/) and [Antigravity CLI](https://antigravity.google/docs/getting-started/) are on your path as `codex` and `agy`. Sign in to both providers.

#### 1. Install Swarx and connect Codex

On macOS or Linux (glibc), x86-64 or ARM64, the first install downloads the latest stable release, checks its SHA-256 digest, and installs it in your home directory.

```sh
installer=$(mktemp) &&
  curl -fsSL https://raw.githubusercontent.com/stillpluto/swarx/main/scripts/install-cli.sh -o "$installer" &&
  sh "$installer" --connect codex agy &&
  rm -f "$installer"
```

Append `--dry-run` after `--connect codex agy` to preview changes. The script reuses an existing Swarx installation. If the new command isn't on your path, run `export PATH="$HOME/.local/bin:$PATH"`.

In your project, list models once you have authorized discovery for all eligible installed drivers. Look for model names under `Models for agy`. If prompted to sign in, run [`agy acp --login`](https://antigravity.google/docs/cli/acp/) and retry.

```sh
swarx models --refresh
```

#### 2. Ask for a second opinion

Reopen Codex and start a new conversation in a Git repository with an uncommitted change. Pick a change you can share with both providers.

> $swarx Ask Antigravity to review my uncommitted changes without editing files. Check each finding against the code yourself. Report only reproducible issues with file paths and line numbers, or tell me what you checked if none were found.

The lead should return the review in the same conversation. To see the handoff, run `swarx status` in another terminal, then use the task ID in `swarx board --task <id>`. Check who reviewed the change and what evidence they posted.

### Follow the current task

Run `swarx view --task <id>` to open the [read-only task view](web/README.md) in your browser. Use **All tasks** to switch between tasks on the same daemon. Ending the command stops the view. Task creation and reopening do not launch a browser.

## Start from another client

Run setup for the client where you **start** a task. Reopen the client after setup. You can skip setup for clients used only as background workers.

| Start in | Run once | Example prompt |
| --- | --- | --- |
| Antigravity CLI | `swarx setup agy` | `/swarx Ask Codex to review my diff.` |
| Codex | `swarx setup codex` | `$swarx Ask Antigravity to reproduce the failing test.` |
| Claude Code | `swarx setup claude` | `/swarx Ask Codex to trace this error to its source.` |

Setup links the Swarx skill. Codex setup also registers a global MCP server. In v0.1.0, Codex and Claude Code setup additionally install a session hook by default. Run `swarx setup --help` for version-specific options.

To [share tool results](skills/swarx/references/task-context.md), install a project hook for agy, Codex, OpenCode, Pi or Claude Code. Enable sharing for one task round. Workers can look up file excerpts, command output and imported text on demand, even after collection stops. [Client checks and limits](docs/context-results.md) cover all five hosts.

All five clients can also launch from the terminal using `swarx team --agent <client>`. The automatic setup commands above cover the three supported foreground integrations. Pi and OpenCode can use the CLI or configure the lead stdio MCP server (`swarx mcp --mode lead --lead-agent pi` or `swarx mcp --mode lead --lead-agent opencode`) in their own client.

Background workers use separate drivers. Antigravity uses `agy acp`, Codex uses [`codex-acp`](https://github.com/agentclientprotocol/codex-acp), Claude uses `claude-code-acp`, Pi uses `pi`, and OpenCode uses `opencode acp`. Codex can fall back to `npx` for execution, while model discovery needs a local `codex-acp`. Run `swarx doctor --json` to check installation and `swarx models` in the project when discovery is authorized. Project and task profile allowlists still restrict discovery and dispatch.

## What happens when a fix fails review?

The [CSV export test](tests/e2e/csv_export_e2e_test.go) exercises this sequence with scripted agent turns, a real Git repository, and real tests.

1. **Submit.** The author fixes a blank line in exports with no orders and delivers the result. Shared Git work is bound to a tree ID that includes current staged, unstaged and unignored files.
2. **Verify.** The verifier checks that version. Names with special characters still break the export. The failing case goes back to the original author.
3. **Retest.** The author switches to a CSV writer and submits a new delivery number. The verifier checks the new version and records `pass` or `fail`. A stale verdict cannot accept a superseded delivery.
4. **Merge only when requested.** Uncommitted isolated work can be reviewed as a Git tree. After an authorized commit, submit and verify the commit before merging. Merge requires the target branch and exact verified commit, a clean checkout, and allows fast-forward only. Failed merges and discarded candidates preserve their worktrees and branches. You can leave a verified result unmerged.

A non-Git workspace supports investigation, manual verification and test conclusions, with no automatic version check or branch merge.

## Find and resume inactive tasks

Run `swarx status --overview --workspace .` for open tasks, next steps and up to five recent archives. Use `swarx status --phase interrupted` to find work that needs recovery or `swarx status --phase ready_to_complete` to find results awaiting closure.

`swarx status --stale` lists open tasks with no running members and at least 24 hours of inactivity. The daemon archives inactive rounds after seven days. To pause a round sooner, run `swarx archive --task ID` when no members are running. Find archives with `swarx status --status archived`. Run `swarx restore --task ID` to resume the same round, then answer questions or retry members as needed. Archiving preserves files, branches and deliveries. Archiving releases the shared directory. A conflicting writer prevents restore from reclaiming it.

When existing deliveries cover the goal, use `swarx complete --task ID --discard-assignments 1,3 --summary "Covered by the other deliveries"`. This withdraws only explicitly numbered, inactive, unsubmitted and unpaired assignments. If completion fails, every assignment stays unchanged.

## Inspect and clean up isolated worktrees

`swarx worktrees list` shows retained checkouts across task rounds, branches, file sizes and protection reasons. It counts unregistered directories separately. They require an explicit `--orphans` cleanup. Sizes exclude shared Git history and may differ from reclaimed disk space.

Preview with `swarx worktrees cleanup --task ID`. Add `--worker WORKER_ID` to narrow the selection. Use `--apply` only after reviewing the preview. By default, cleanup removes clean, unused checkouts of finished rounds whose commits are in the original task branch. Reopening a task keeps earlier completed rounds eligible. The current round of an archived task stays protected. Cleanup keeps the branches.

## Install from source or update

For the current development version, install the Go version in [go.mod](go.mod), then run the installer from the checkout.

```sh
git clone https://github.com/stillpluto/swarx.git
cd swarx
./install.sh
```

The current development version uses the v2 protocol and a separate `state-v2.db` in the state directory. Finish existing tasks before updating. The previous `state.db` is retained without migration. Keep the checkout because the source install links to its skill files. To install or update just the CLI, omit `--connect codex agy` from the install command above. To pin a [release](https://github.com/stillpluto/swarx/releases), replace `--connect codex agy` with a stable tag, for example `sh "$installer" v0.2.0`. Use `command -v swarx` to check which binary is active. If Codex setup reports a conflicting MCP registration, inspect it with `codex mcp get swarx`. Setup leaves the existing entry intact. If `swarx doctor --json` reports `daemon_stale: true`, let active tasks finish before restarting `swarxd`.

<details>
<summary>Maintainers · Package and verify a release</summary>

Use **Actions → Release → Run workflow** with a version such as `v1.2.3` for a dry run. The [release workflow](.github/workflows/release.yml) builds on four runners and checks the packaged CLI, skill setup, and a task lifecycle against the daemon. Dry-run artifacts expire after one day. Pushing a `vX.Y.Z` tag publishes the archives, installer, checksums, and release notes after all four checks pass.

On Apple silicon, run these commands to reproduce the checks locally.

```sh
release_dir=$(mktemp -d)
scripts/package-release.sh v0.0.0 "$release_dir"
scripts/verify-release.sh v0.0.0 "$release_dir" darwin-arm64
```

</details>

## Further reading (in Chinese)

[Architecture](DESIGN.md) · [Authorization and guardrails](docs/policy.md) · [Agent operations](skills/swarx/references/operations.md) · [Earlier collaboration experiments](docs/agent-communication.md)
