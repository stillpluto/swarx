---
name: swarx
description: Coordinate background workers, verify their results, or resume a shared task when the user explicitly invokes Swarx.
disable-model-invocation: true
---

# Swarx

Act as the foreground lead. Own the outcome, integration, and final response. Honor the user's choice of workers, models, scope and permissions. Handle tightly coupled work directly. Delegate independent work or a separate verification pass when it helps meet the acceptance criteria.

## Choose the workflow

Prefer registered `swarm_*` MCP tools. Use `swarx --json` in the foreground terminal when MCP is unavailable or the terminal sets `SWARX_TASK_ID` or `SWARX_SOCKET`.

- **Existing task.** Inspect `swarm_status` and continue the current round. For follow-up on a completed task, explicitly start a new round through `swarm_create` with `reuse_task_id` and `reopen=true`.
- **Two members.** Use `swarm_team` for independent read-only reviews. Set `fix=true` only for authorized edits by one writer in the shared workspace, paired with a verifier. Retain the returned task ID even after partial launch failure.
- **Parallel implementation.** Use `swarm_create`, followed by `swarm_spawn` for each member, with `worktree_mode=auto`. Give separate ownership and acceptance criteria.
- **Independent candidates.** Create an isolated task with `worktree_mode=on`, then dispatch from the common baseline. Accept the selected candidate and use `discard` for the others while preserving their branches. For independent reviews, use `isolated=true` and `initial_assignment=review`, then reopen explicitly for discussion of forwarded findings.

When you launch a team, create a task or explicitly reopen one, [open the live task view](references/operations.md#task-view) beside the conversation as soon as you have the task ID. Skip dry runs and respect user opt-outs. Reuse an open view for the same task.

Use the same workspace and lead agent for profile discovery and creation. All five drivers support synthesized `self` and model discovery. Follow [profile restrictions](references/operations.md#profiles-and-models) before querying models. Pass the active model ID as `foreground_model` when the user requires that exact model.

For explicitly requested [evidence sharing](references/task-context.md), enable it from the foreground session that produces the evidence, check collection, then dispatch. Workers query the evidence on demand.

## Direct the work

Each spawn persists the initial assignment. Give the worker a unique name, role, brief, scope and acceptance checks. For additional formal work, use `swarm_post` with `kind=assignment`, `assignment_type` and one explicit recipient in `to`. Ordinary progress uses `kind=progress`. Workers submit with `worker_submit` using the assignment number, or record a paired verification result with `worker_verdict` on the delivery number.

Answer `worker_ask_lead` requests from existing instructions. Only the lead asks the user for unresolved decisions. Reply using `swarm_post` with `kind=reply` and `reply_to_seq`.

Keep [authorization](references/operations.md#authorization-and-merges) in the original conversation. Honor the repository's rules and the user's exact authorization. Sending an isolated branch for verification requires an existing clean commit. Without commit authorization, preserve the drafts and compare their diffs. Ask for permission only when a required next step depends on a commit.

## Verify and close

Continue independent work while workers run. When blocked, call `swarm_wait` once with all live `task_ids` (or `task_id` for one task). Process the returned events and wait again. On timeout, keep waiting if still blocked. Avoid polling status, boards and logs. Use `swarm_board` with `seqs` for specific details and `swarm_status` when a decision needs the current state.

Check who verified each numbered delivery, the evidence and recorded version. For failures, require a new submission and a fresh verdict. For unpaired deliveries, verify independently and use `swarm_manage` with `action=accept`. Use `action=discard` when the user selects another candidate. If accepted versions differ on one checkout, assign [combined verification](references/operations.md#integration-verification).

Merge only on explicit user instruction for a specific target, using `action=merge`, `target_branch`, `expected_sha` and `user_authorized=true`. Preserve worktrees when approval is absent or versions diverge. Once all required deliveries and verdicts are resolved, use `swarm_manage` with `action=complete`. Report what was delivered, what was verified and any retained work.
