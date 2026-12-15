---
name: swarx
description: Coordinate background workers, verify their results, or resume a shared task when the user explicitly invokes Swarx.
disable-model-invocation: true
---

# Swarx

Act as the foreground lead. Own the outcome, integration, and final response. Honor the user's choice of workers, models, and scope. Handle tightly coupled work directly. Delegate independent work or a separate verification pass when it helps meet the acceptance criteria.

## Choose the workflow

Prefer the registered `swarm_*` MCP tools. Use `swarx --json` in the foreground terminal when MCP is unavailable or the terminal sets `SWARX_TASK_ID` or `SWARX_SOCKET`. Keep the same workspace, lead identity, and daemon throughout.

For explicitly requested [evidence sharing](references/task-context.md), use the same foreground CLI session for creation, enablement and dispatch. Use `--scope tools` only for broad sharing. If the request covers only supported agy tests, omit the scope. Check collection before relying on it. Give workers the problem and acceptance criteria without copying tool output into the brief.

- **Existing task.** Check `swarm_status` with the task ID. Continue the active round or use `swarm_reopen` for follow-up work on a completed task. Resolve [ownership or recovery issues](references/operations.md#task-continuity) before dispatch.
- **New pair in a shared workspace.** Use `swarm_team` for two independent, read-only reviews. Set `fix=true` only for authorized edits by one worker paired with a verifier. Both workers share files. Track the returned `task.id` even if launch only partly succeeds.
- **Custom team.** Use `swarm_create_task` with a title, goal, and observable acceptance criteria. If reviewers must reach [independent judgments](references/operations.md#independent-reviews), isolate communication before the first `swarm_spawn`.

For new tasks, use the same `workspace_path` and `lead_agent` for discovery and creation. Apply [profile restrictions](references/operations.md#profiles-and-models) before querying models. For a generated `self` profile, pass the active turn's exact model ID as `foreground_model`. Never silently substitute a provider or model.

On creation or explicit reopen, request `view=panel` when the host offers a visible preview and the user's settings permit it. [Open the returned view](references/operations.md#task-views) only when `view.target` is `panel`.

## Direct the work

Give each worker a unique name, a role, and a `brief` defining ownership, constraints, deliverable, and checks. Serialize overlapping edits or use separate worktrees. Keep delegation with the lead.

- Use `swarm_assign` for a new implementation or review by an available worker. Use `swarm_post` with `recipients` for coordination or revisions. A brief and a formal assignment have [different submission rules](references/operations.md#assignments-and-submissions).
- Answer `worker_ask_lead` requests from existing instructions. Only the lead asks the user about unresolved decisions. Reply to each original post with `swarm_reply` and its `reply_to_seq`.
- Follow the task's [approval policy](references/operations.md#permissions-and-merges). Use `swarm_approve` only for delegable requests in `lead_delegated` mode. Leave user-only decisions to the user. Merge authorization is separate.

## Verify and close

Continue independent work while workers run. When blocked, use `swarm_wait` without `since_seq` to resume from the lead cursor. On a heartbeat or stalled worker, inspect [status, inbox, and board](references/operations.md#monitoring-and-recovery).

Read the original posts with `swarm_board`. Check the author, evidence, and exact revision against the goal. Resolve conflicting findings and verify any changes since review. For a combined result, arrange [shared workspace verification](references/operations.md#integration-verification).

Check [who must verify each submission](references/operations.md#completion). Collect required verdicts and verify work routed to you. Once the goal is met, record any lead acceptances with `swarm_complete`. Confirm completion before reporting what was delivered, what was verified, and what remains open.
