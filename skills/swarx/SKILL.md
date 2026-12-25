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
- **Parallel implementation.** Use `swarm_create`, followed by `swarm_spawn` for each member, with `worktree_mode=auto`. Use `on` when every writer needs a separate checkout, even without commit permission. For project naming rules pass a new local `branch_name` at spawn (auto isolates, off conflicts). Keep the assigned paths and branches. Never ask workers to create or switch checkouts. Resolve conflicts before editing. Progress cannot replace a submission. Give separate ownership and acceptance criteria.
- **Independent candidates.** Create an isolated task with `worktree_mode=on`, then dispatch from the common baseline. Accept the selected candidate and use `discard` for the others while preserving their branches. For independent reviews, use `isolated=true` and `initial_assignment=review`, then reopen explicitly for discussion of forwarded findings.

When you launch a team, create a task or explicitly reopen one, [open the live task view](references/operations.md#task-view) beside the conversation as soon as you have the task ID. Skip dry runs and respect user opt-outs. Reuse an open view for the same task.

Use known IDs directly. Prefer a matching `profile_id` or use `agent` and `model` for one-off choices. For [discovery](references/operations.md#profiles-and-models), `swarm_list_profiles` lists presets. Add `include_models=true` and `agent` to query one driver. Save reusable choices with `swarm_set_profile` only when authorized. Use `self` with `foreground_model` to match the exact lead model.

For explicitly requested [evidence sharing](references/task-context.md), enable it from the foreground session that produces the evidence, check collection, then dispatch. Workers query the evidence on demand.

## Direct the work

1. **Assign.** Give each worker a scope, result and checks. Spawn creates the first numbered assignment. Use `swarm_post(kind=assignment, assignment_type=..., to=[name])` only for a separate deliverable.
2. **Wait.** For one task use `swarm_wait(task_id=...)`. For several tasks use [one overview](references/operations.md#monitoring-and-recovery) with `swarm_status(task_ids=[...])`. Pass its `next` map back as `since_seqs` with `timeout_seconds=60` to wait, or without a timeout to drain `more` pages. Stop when `next` is empty. Avoid per-task polling. Use `swarm_board(task_id, seqs=[seq])` for specific evidence.
3. **Decide.** Use `swarm_post(kind=revision, assignment_seq=N, body=...)` to redirect work in flight or invalidate a delivery. The worker resubmits under N with the latest revision number. Use directed progress for live notes without requiring resubmission and reply with `reply_to_seq` for clarification. Only the lead asks the user.
4. **Recover.** For `idle_without_delivery` check the missing assignment. For quota errors wait for reset or use an authorized alternative. When an independent reviewer is replaced, check the new report, stop the old worker if active, then use `swarm_manage(action=discard, assignment_seq=OLD, replacement_seq=NEW_DELIVERY, summary=...)`. Keep mandatory checks intact.
5. **Close.** When the goal is met and work is in, use `swarm_manage(action=complete, summary=...)`. When other deliveries cover missing unpaired work, explicitly name the inactive assignments in `discard_assignments` and explain why. Archive paused tasks to release the shared directory before starting follow-up work. Check any `workspace_warning` against the assigned path and tree. Unpaired submissions can close unverified on new tasks. Record actual checks with `accept`.

## Verification and authorization

Choose checks based on the user's requirements and risk. Use `accept` to record a checked delivery. Older tasks (`lead_completion=false`), assigned verifiers and [combined reviews](references/operations.md#integration-verification) still require verdicts. Use `discard` for candidates the user declined.

Keep [authorization](references/operations.md#authorization-and-merges) in the original conversation. Uncommitted changes are delivered as Git trees. To merge, submit and verify an authorized commit from a clean branch. Merge only on explicit user instruction with `target_branch`, verified `expected_sha` and `user_authorized=true`. Preserve worktrees when authorization is absent or versions differ.
