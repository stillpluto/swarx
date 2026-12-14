# Swarx operations

Use the section that matches the next decision. For CLI syntax, run `swarx <command> --help` in the foreground terminal. Put flags before positional text.

## Task continuity

Check the task ID, workspace, round, and `lead_owner` with `swarm_status` or `swarx status`. If several conversations share an MCP server without distinct session identities, use each conversation's foreground terminal with its host session ID or a distinct `SWARX_LEAD_SOURCE`.

| Task state | Action |
| --- | --- |
| Open with workers | Continue the current round. Inspect existing assignments before adding work. |
| Open without workers | Use `reuse_task_id` on `swarm_create_task` or `create --reuse-task` to update the task in place. |
| Completed | Use `swarm_reopen` or `swarx reopen` to start a new round. Restore any isolation rules before dispatch. |
| Failed or cancelled | Create a new task. |

Spawning, posting an ordinary message, or reusing a completed task can reopen it. Use read-only status and board queries for inspection. A retry can reopen a round only if it had no isolation or threads. A reused name identifies a new worker in the new round.

For an ownership conflict, identify the current owner first. Transfer control only at the user's request, from the receiving session, using `swarx takeover --task <id> --from <lead_owner>`.

## Profiles and models

Model discovery can start local drivers. Restrict both discovery and dispatch to the user's authorized choices. An installed or signed-in client alone grants no permission.

| Operation | MCP | CLI |
| --- | --- | --- |
| Discover profiles | `swarm_list_profiles` with `task_id` or workspace and lead | `profiles list` with `--task` or `--workspace` and `--lead-agent` |
| Limit discovery | `task_allowlist` | `--allow` |
| Limit a new task | `allowed_profiles` | `create --allow-profile` |
| Use a named profile | `swarm_spawn` with `profile_id` | `spawn --profile` |
| Make a one-time selection | `agent`, `model`, optional `thinking` | `--agent`, `--model`, optional `--thinking` |

Use exact IDs from the authorized catalog. Leave unspecified settings unchanged. For the generated `self` profile, obtain the active turn's model from the host or `swarx current-model --lead-agent <client>`. Supported CLI clients can resolve it with `--foreground-model current`. If a required choice cannot be verified, explain what is missing. Never print the environment, credentials, or raw session history.

For a new pair, `swarm_team` takes a `goal`, a `profile` for the first worker (default `self`), and a `reviewer` for the second (default the first profile). The CLI uses `swarx team` with `--agent` for the lead and `--profile` and `--reviewer` for the workers. Preview with `dry_run=true` or `--dry-run`. If setup must precede dispatch, create the task and spawn workers separately.

Change persistent settings only when requested. `swarx profiles set` replaces the named profile and defaults to global scope. For project changes, use `--scope repo` and preserve existing fields the user wants to keep. Use `swarx profiles allow` to narrow project access. Validate with `swarx profiles validate --allow <profile>` and confirm the effective selection. Refresh a specific catalog with `swarx models --allow <profile> --refresh`.

## Task views

Honor explicit browser or disabled settings. If the host has a visible preview tool, request `view=panel` on team launch, task creation, or explicit reopen. The CLI flag is `--view panel`. Otherwise omit the option and let Swarx choose.

Read `view` from the result or `data.view` from CLI JSON. For `target=panel`, immediately open that response's `view.url` beside the conversation. In Codex, use `open_in_codex` with `placement=right`, `target.type=browser`, and `target.url` set to that URL. If the preview fails, use `swarx view --task <id> --view browser` in the same environment.

For `link`, relay the warning and link to the user. For `app`, `browser`, `existing`, or an absent view, take no further display action. Keep local URLs out of worker messages. A display failure leaves the task intact.

## Assignments and submissions

Set file ownership and the expected deliverable in each brief. For a new formal assignment, use `swarm_assign` or `swarx assign` with one available current-round `member`, an `assignment_type`, and a `body` that states the acceptance criteria. Serialize formal implementation assignments in the same workspace. Keep the original assignment for rework.

| Work issued | Required response |
| --- | --- |
| Ordinary brief | Report findings on the board. For changes, use `worker_submit_verify` and **omit** `assignment_seq`. |
| Implementation assignment | Use `worker_submit_verify` with the original assignment's board sequence as `assignment_seq` on every submission. |
| Review assignment | Inspect the recorded workspace version. Use `worker_post` with `assignment_seq`, `result` (`pass` or `fail`), and supporting evidence in `body`. On recheck, keep the assignment number and set `review_seq` to the new notice's sequence. |

For coordination, use `recipients` or `post --to` to notify current workers or role groups directly. Text mentions have no routing effect. Without recipients, matching thread subscriptions can still notify readers.

## Independent reviews

For independent first judgments, call `swarm_thread` with `action=isolate` or `swarx thread isolate` before the first spawn. Give workers equivalent source material. Check their actual worktrees and starting revisions separately. Shared files and prior sessions can reveal another reviewer's conclusions.

If reviewers need a named thread, have them wait until you can create it with current worker IDs. Choose `star` for lead-to-worker communication, `peer` for a pair, `mesh` for a group, `pipeline` for ordered delivery, or `custom` for explicit writers and readers.

- `immediate` shares each post as it arrives.
- `barrier` freezes each writer's first post and releases copies when all have responded. With `share=evidence`, only the dedicated `evidence` field is released. Use a new thread and `cites` for revised judgments.
- `late_fusion` keeps each submission visible only to its author and the lead.

Specify subscribers for notifications. Use `audit` to distinguish delivery, reading, and citation. Investigate missing submissions before using `advance` with a reason to release an incomplete barrier. Use `close` to end the exchange. In an isolated round, only explicitly paired verifiers receive submissions. Unpaired submissions go to the lead.

## Permissions and merges

Check new-task defaults with `swarx policy show` and the active task with `swarm_status`. Project settings override global defaults. Hard denials apply in every mode.

- In `always_allow` mode (the default), Swarx automatically approves delegable requests that would otherwise require confirmation.
- In `lead_delegated` mode, use `swarm_approve` or `swarx approve --as-lead` only within the delegated scope.
- For `manual` or `non_delegable` requests, explain the operation and impact. Give the user the task and request IDs so they can run `swarx approve --task <task> --id <request>` with `--allow` or `--deny`. Never act as the user or change the approval mode.

Follow the host's permission process for local socket access. Driver sandbox permissions and task approvals apply separately. Codex sandbox expansion requires a user decision unless an effective global rule explicitly allows it. External MCP tools without a matching rule require user approval. Workers cannot call lead tools.

Check the repository's commit policy before dispatching changes to isolated worktrees. Submitting from a worktree can create a commit. For a merge, confirm explicit authorization, `allow_lead_merge`, and a passing verdict on the exact branch tip before using `swarm_merge`. Preserve the branch and worktree if authorization is missing, the revision changes, or conflicts arise.

## Monitoring and recovery

Use `swarm_wait` or `swarx --json wait` when you need a worker event. Inspect `swarm_inbox` for pending requests and `swarm_board` with `seqs` for original posts. Board reads leave the lead cursor unchanged.

| Signal | Response |
| --- | --- |
| `board_message` or `ready_for_lead` | Check the author, revision, and pending assignments. Distinguish progress from a formal verdict. |
| `clarification_requested` | Resolve routine details or ask the user, then reply to the original post sequence. |
| `permission_requested` | Apply the [active approval policy](#permissions-and-merges). |
| `heartbeat` or `monitor_ping` | Check status, inbox, and recent posts. Read-only findings may already be available. |
| `rework_escalated` or `merge_conflict` | Preserve the submission, inspect the diff and failed checks, and identify the decision or correction needed. |

Use `swarm_worker` to stop an unneeded worker, retry a stopped or failed worker after resolving the cause, or switch profiles with `action=switch_profile` and `profile_id`. Respect any explicit model restriction. Switch only to an authorized fallback or a choice confirmed by the user.

## Integration verification

For shared workspaces, verification covers the whole workspace by default. Narrow it with `verify_paths` or repeated `--verify-path` only when the full input set, including dependencies, is known. Keep temporary artifacts in the verifier's evidence directory. Include deliverable tests in the submitted version.

When several workers need a single combined verdict, collect the relevant `submit_verify` posts and designate an independent verifier in the shared workspace.

1. Before testing, the verifier calls `worker_integration_snapshot` with `covered_submit_seqs`. Include any additional inputs in `verify_paths`. Git snapshots include the repository and declared paths. Other workspaces combine the submission scopes.
2. Test in the returned `worktree_path`. Use `worker_report_verify` with `integration_snapshot_seq`, `result`, and `summary`. For failures, include `failed_tests` and `repro_steps`.
3. After a formal `verify_pass`, complete normally. If inputs changed, take a fresh snapshot and rerun the checks. Uncovered submissions and isolated branches still need their own verdicts.

## Completion

Before closing, check for active or blocked workers, `pending_assignments`, and unresolved submissions. Compare the original submissions with subsequent verdicts. Follow any recheck notice for changed inputs. A dedicated verifier must resolve submissions routed to that verifier.

For each pending submission routed to the lead, verify the actual work and supply its sequence in `accept_submits` with a `reason` on `swarm_complete`. The CLI accepts repeated `--accept-submit` with `--reason`. Check the declared inputs even if a later submission covers the entire workspace.

Use `interrupt` with a reason only for a deliberate early stop. Report unresolved work to the user. Forced worktree cleanup is a separate decision.
