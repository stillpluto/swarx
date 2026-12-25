# Swarx operations

Use the section that matches the next decision. For CLI syntax, run `swarx <command> --help` in the foreground terminal. Put flags before positional text.

## Task continuity

Check the task ID, workspace and round with `swarm_status` or `swarx status`. Any foreground session can inspect and continue tasks.

| Task state | Action |
| --- | --- |
| Open with workers | Continue the active round. Inspect existing assignments before adding work. |
| Empty open task | Use `reuse_task_id` on `swarm_create` or `create --reuse-task-id ID` with the updated title and goal. |
| Completed | Use `swarm_create` with `reuse_task_id` and `reopen=true`, or `swarx reopen --task ID`. Set `isolated=true` / `--isolated` for an independent new round. |
| Failed or cancelled | Create a new task. |

A reused member name identifies a new worker in the new round. Old isolated posts remain private to their recorded audience. Resume or retry the current worker only while its round remains open.

## Task view

From the lead session, run `swarx view --task ID --json` against the same daemon, even if you launched the task through MCP. Keep the command running in a separate terminal session while the task is active. Read `data.url` from the first JSON response without waiting for the command to exit.

Open that URL in the client's built-in preview (the right panel in Codex). If preview is unavailable or fails, share the link in the current conversation. Keep local URLs out of worker messages. If the view fails to start, continue with status and board queries. Stop the view process you started when the task ends.

## Profiles and models

All five drivers (`agy`, `codex`, `claude`, `pi`, `opencode`) support synthesized `self` and direct model choices. Model discovery can start local drivers. Check the user's allowed services before querying models, including automatic discovery. With no project or task restrictions, discovery can query all eligible installed drivers. Use `swarx doctor --json` for installation checks before a scan.

| Operation | MCP | CLI |
| --- | --- | --- |
| List presets | `swarm_list_profiles` with `task_id` or workspace and lead agent | `profiles list` with `--task` or `--workspace` and `--lead-agent` |
| Discover models | Add `include_models=true` and optional `agent` | `models --agent DRIVER` or `profiles list --include-models` |
| Save or replace an authorized preset | `swarm_set_profile` with `scope=repo` or `global`, `id`, `agent` and desired settings | `profiles set --scope repo --id NAME --agent DRIVER` |
| Limit discovery | `task_allowlist` | `--allow` |
| Limit a new task | `allowed_profiles` | `create --allow-profile` |
| Use a named profile | `swarm_spawn` with `profile_id` | `spawn --profile` |
| Make a one-time selection | `agent`, `model`, optional `thinking` | `--agent`, `--model`, optional `--thinking` |

Use the same workspace for discovery and dispatch. Refresh explicitly requests fresh model choices. Project and task allowlists restrict both discovery and dispatch. A restricted preset with no explicit model grants use of its driver defaults. A pinned catalog choice requires the exact allowed model ID. For synthesized `self`, leave unspecified model and thinking settings at the driver's defaults. If the active model is required, obtain its exact ID from the host or `swarx current-model --lead-agent agy` or `--lead-agent codex`, or pass `--foreground-model current` in those supported clients. Never print environment secrets, credentials, or raw history.

`swarm_team` takes a `goal`, `profile` for the first member (default `self`) and optional `reviewer` for the second. The CLI uses `swarx team --agent codex --profile PROFILE --reviewer PROFILE "goal"`, or any supported driver. Preview with `dry_run=true` or `--dry-run`. Preview checks local configuration and paths. Launch confirms model availability and authentication.

## Assignments and submissions

| Workspace mode | Meaning |
| --- | --- |
| `auto` (default) | The first writer shares an available checkout. If another task already holds it for writing, or this task has another writer, use an isolated worktree. |
| `on` | Dedicated Git worktree and branch. In an isolated candidate comparison, every candidate starts from the same pinned base SHA. |
| `off` | Share the directory within one task, e.g. a writer and its verifier. If another task holds it, continue that task or choose a different checkout. |

Pass `branch_name` to `swarm_spawn` or `--branch-name pluto/feat/export` to `swarx spawn` for a new local branch. This selects isolation in auto mode. Override a shared task default with `worktree=on`. To continue an existing branch, resume its original member. Keep the registered branch and path even when two branches point to the same commit.

Read-only review members can use the shared directory without a writer slot. A non-Git directory cannot be isolated into branches. Serialize its write assignments.

`swarm_spawn` persists a numbered initial assignment. Use `initial_assignment=review` for independent investigations and `implementation` for edits. Register any paired verifier first and pass its name in `verifier` when spawning the writer. For a correction, send `swarm_post` with `{"task_id":"T","kind":"revision","assignment_seq":1,"body":"Check empty inputs too"}` or run `swarx post --task T --kind revision --assignment-seq 1 --body "Check empty inputs too"`. This steers the original assignee, who resubmits with the same `assignment_seq` and the latest revision post number as `revision_seq`. The old result remains in history and loses its verification and merge eligibility. Only create another assignment for an independent deliverable.

| Work issued | Required response |
| --- | --- |
| Investigation or independent review | `worker_submit` with `assignment_seq` and findings, checks and supporting evidence. |
| Implementation | `worker_submit` with `assignment_seq` and summary; include relevant test commands and sample paths. For rework, keep the original assignment number and submit again to obtain a new delivery number. |
| Paired verification | `worker_verdict` with the exact `delivery_seq` tested, `result=pass` or `result=fail` and evidence. For failure, include failed tests and reproduction steps. Retry must retain the original pending delivery. |

Use `to` or `post --to` for explicit wakeups. Text mentions are ordinary text. A progress post with no recipient is a board note. Answer a numbered clarification using `swarm_post(kind=reply, reply_to_seq=..., body=...)` or `swarx post --task ID --kind reply --reply-to-seq NUMBER --body "answer"`.

## Independent reviews

Create the round with `isolated=true` (CLI `create --isolated`). Give independent workers equivalent source material and use `initial_assignment=review`. Unpaired reports go to the lead. The isolated board exposes a worker's own messages, assignments, lead responses, paired deliveries and relevant verdicts. Shared files and prior content outside the board can still affect independence.

To discuss first-round findings, close the review and explicitly reopen the task. Forward the selected points through a new lead post or assignment without copying other draft reports. For competing implementations use `worktree=on` for each, review their diffs and checks, accept one and discard others by delivery number. Discard resolves the task's delivery status while preserving every candidate.

## Authorization and merges

Authorization follows the original conversation. Ask the user only for unresolved permissions or decisions. The local drivers answer routine permission callbacks synchronously. Damage-prevention guardrails are separate from the task's editing, Git and service scope. Workers cannot call foreground tools or make merge decisions.

Follow the repository's commit rules. Submit from the assigned checkout with `worker_submit`. Isolated drafts use a Git tree snapshot without staging or committing. A clean isolated branch must have a new commit. Review drafts with `swarx diff --task ID --worker NAME`. A tree verdict never authorizes a merge. For an unsubmitted candidate the user rejects, stop it if still active and use `action=discard` with its `assignment_seq` (CLI `verdict --assignment-seq NUMBER --result discard --summary "reason"`). This leaves the uncommitted work intact.

For an explicit merge, check the requested target branch, latest passing delivery and exact verified SHA. The target checkout must be clean and the merge fast-forwardable.

```sh
swarx merge --task ID --worker NAME --expected-sha SHA --target-branch main --user-authorized
```

The equivalent MCP operation is `swarm_manage(action=merge, worker_id=..., expected_sha=..., target_branch=..., user_authorized=true)`. The user needs to authorize this exact operation before setting the flag. If authorization, versions or branch ancestry fail, retain the branch and worktree. Obtain authorization and re-verify any updated commit. Passing or discarding a delivery does not authorize deleting its worktree, pushing it, or rewriting history.

## Monitoring and recovery

Check `phase` and `next_action` before waiting. For `interrupted` work, resolve the stopped assignment or retry the member. For `ready_to_complete`, review the goal and results before completing. `stale` flags 24 hours without activity or running members. After seven days the daemon archives inactive rounds. A workspace overview lists up to five recent archives separately. Use `swarm_manage(action=restore, task_id=...)` to continue an archived round without starting workers. Use `action=archive` to set aside inactive work. Archiving releases the shared directory and keeps the verdicts and files intact. Restore cannot take a directory from another writer.

For a checkout conflict use `swarm_status(workspace_path="/absolute/project")` or `swarx status --overview --workspace .` to find open tasks registered at that root. Inspect the blocking task by ID for its assignment, worker and latest delivery. For missing work, ask the original member to submit from the assigned checkout. Review submitted work before closing a finished task. If the task is paused, archive it to release the shared directory. When the remaining deliveries cover the goal, use `swarm_manage(action=complete, discard_assignments=[1,3], summary="Covered by other deliveries")` to withdraw specific inactive, unsubmitted and unpaired assignments. The CLI equivalent is `swarx complete --task ID --discard-assignments 1,3 --summary "Covered by other deliveries"`. A failed completion leaves the assignments unchanged.

For parallel work start with `swarm_status({"task_ids":["a","b"]})` or `swarx --json status --task a,b`. Each task shows active or blocked members, their activity age and outstanding numbers, the next action, and up to five recent actionable updates. An `earlier` flag means the initial view omitted older notices. Start at zero for a full replay of currently actionable notices in this round.

Pass the returned `next` object as `since_seqs`. For example, `swarm_status({"since_seqs":{"a":12,"b":31},"timeout_seconds":60})` waits for a board change or a change that needs attention. The CLI equivalent is `swarx --json status --since-seqs '{"a":12,"b":31}' --timeout 60`. Use the updated map each time. If any task has `more`, read the next page immediately. Closed tasks drop out of `next`. On timeout check active members and keep waiting if needed. This view leaves the separate `swarm_wait` queue intact. Use one workflow to avoid seeing the same updates twice.

On failure check `error_code`, `retryable` when known, and the diagnostic. A quota reset estimate comes from the driver. Wait for reset or switch to an authorized profile. When replacing or withdrawing an inactive, unsubmitted unpaired assignment (review or implementation), check the replacement delivery if any, stop the old worker if active, then retire its assignment with `swarm_manage(action=discard, assignment_seq=3, replacement_seq=11, summary="Covered by the new delivery")` or `swarx verdict --task ID --result discard --assignment-seq 3 --replacement-seq 11 --summary "Covered by the new delivery"`. The replacement number is a same-type delivery whose verdict stays unchanged. Omit `replacement_seq` when withdrawing an assignment that is no longer needed.

For concurrent tasks, call `swarm_wait` with `{"task_ids":["a","b"],"timeout_seconds":60}` or run `swarx --json wait --task a --task b`. One call waits for any listed task. A submission carries both its delivery number (`seq`) and the original `assignment_seq` for revisions. It returns one compact event per ready task in input order, or `events: []` on timeout. Only returned events advance their task cursors. Wait again for queued successors. Fetch a full post only when needed with `swarm_board` using its `task_id` and `seqs: [seq]`.

Use `task_id` alone for one event summary or timeout heartbeat. MCP `swarm_wait` (single task) and `swarm_status` support `detail=true` for full results. Submission and verdict receipts identify posts by number without repeating evidence. Only single-task waits support `since_seq` for replay without advancing the cursor. Read-only `swarm_status` returns assignments, deliveries, pending clarifications, merge pauses and the suggested next action. Use `swarm_board` with `seqs` to inspect original posts. Status and board reads do not advance the wait cursor.

| Signal | Response |
| --- | --- |
| `board_message` or `ready_for_lead` | Find the numbered delivery and inspect the evidence. |
| `clarification_requested` | Resolve the question or ask the user, then post a reply referencing the original question. |
| `heartbeat` | Continue independent work or wait again. |
| `monitor_ping` | Check for stalled work and choose a next step. |
| `rework_escalated` or `merge_conflict` | Preserve the delivery, inspect the failed checks or diff, and decide on correction. |

Use `swarm_manage` with `action=stop`, `retry` or `switch_profile` for member operations. Retry after resolving the cause. To open the [task view](#task-view) in a system browser on explicit request, run `swarx view --task ID` without `--json`.

## Integration verification

When `workspace_warning` reports a snapshot matching HEAD, check the assigned checkout and captured tree before accepting claimed edits. Request a revision in that checkout if necessary. A no-change result is valid when the requested state already exists. When the worker has newer unfinished work, intentionally replacing an older delivery requires its `previous_delivery_seq`.

A shared Git delivery refers to the tree of the entire current directory, including staged, unstaged and unignored files. Keep test artifacts in the verifier's designated directory outside the checkout. Ignored untracked files and uncommitted changes inside submodules are outside the tree contract. Non-Git folders provide manual or test conclusions without automatic version checks.

To check several deliveries together, send a verifier a review assignment with their delivery numbers in `covered_submits`. For a shared checkout, choose a shared verifier to check the tree at dispatch. For an isolated branch, group only that worker's deliveries and include the latest submission. The latest tree or clean commit must still match. Resubmit earlier work at the final version if switching from tree to commit. In a private round, use the original paired verifier or have the author resubmit earlier assignments at the final version.

Test every covered requirement at the review post's `worktree_path` and `ref_sha`. Call `worker_verdict` with the exact `review_assignment_seq`, all `delivery_seqs`, the result and evidence. Changed inputs or superseded deliveries require a fresh check.

## Completion

On new tasks (`task.lead_completion=true`), collect unpaired submissions and close with `swarm_manage(action=complete, summary=...)` or `swarx complete --task ID --summary "result"`. Check `verification` separately. Unreviewed deliveries close as `unverified`. Completion never grants merge permission. Record optional checks with `action=accept` or `swarx verdict --task ID --delivery-seq NUMBER --result pass --summary "evidence"`.

Older tasks keep their original verdict requirements across restarts and new rounds. Paired and combined reviews must finish. Resolve missing submissions, rework, questions, merge pauses and verification conflicts. At least one result must remain, including an implementation if one was assigned. `ready_to_complete` indicates that recorded work allows a completion attempt. Completion still checks accepted versions on disk.

Only if the user explicitly ends unfinished work, run `swarx cancel --task ID --reason "reason"`. Cancellation stops workers and preserves the worktrees and verdicts. Report the task as cancelled. It cannot be completed, reopened or merged. MCP does not offer cancellation.
