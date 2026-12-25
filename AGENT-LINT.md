# Agent lint

## Risk table

Choose checks for the behavior being changed. Follow a case link only when you need an example. Skip unrelated rows without reporting them.

| Change | What could disprove success? | Examples |
| --- | --- | --- |
| Defaults or overrides | Omit the option, then try an explicit value, including zero where valid. Confirm the consumer gets the intended configuration. Leave optional choices unset when appropriate. Ask if a required choice is unknowable. | [Defaults](#defaults) |
| Authorization or scope | Try a denied request under a permissive override, then an allowed request. Check what actually starts or leaves the caller, including background work. | [Authorization](#authorization) |
| Preview, refresh or UI | Repeat the ordinary action. Check side effects, visible results and focus. Compare stored records and notification cursors when relevant. | [Observation](#observation) |
| Identity or lifecycle | Reuse a name across a restart or handoff. Reject stale writes and evidence, verify the new owner works, and test recovery after failure. | [Lifecycle](#lifecycle) |
| Delivery or integration | Use the normal entry point in the receiving environment. Check the actual destination, complete result and first usable operation. | [Delivery](#delivery) |
| Verification or fixtures | Prove the inputs differ and the intended failure occurred. Check that a broken implementation fails for the expected reason. | [Verification](#verification) |

## Rule updates

When the user points out an error, extend the matching rule or add one if none fits. State the trigger and a check that would catch the mistake. Link the counterexample when available. Distinguish open issues from verified fixes.

Findings from agents, reviewers or tests alone do not trigger rule updates. Address reproducible defects through fixes and regression tests within scope.

## Case index

### Defaults

- [State directory and derived endpoint](internal/client/client.go)
- [Replay from explicit zero](internal/daemon/team_test.go)
- [Driver aliases and self selection](internal/team/team.go)
- [Isolated configuration and session storage](internal/daemon/workerhome.go)
- [Options swallowed by message text](cmd/swarx/cmd_task.go)
- [Omitted false diagnostic fields](cmd/swarx/cmd_doctor.go)
- [Provider and model selection](internal/acp/pi_driver.go)

### Authorization

- [Inherited worker credentials](cmd/swarx/integration_test.go)
- [Catalog startup during profile resolution](internal/swarm/coordinator.go)
- [Permission targets split across events](internal/acp/opencode.go)
- [Sensitive text in previews](internal/evidence/filter.go)
- [Mandatory denial before overrides](internal/daemon/adapters.go)
- [Discovery during listing and preview](cmd/swarx/cmd_profiles.go)

### Observation

- [Multi-task waits](internal/daemon/multiwait_test.go). When blocked on several tasks, repeated status and board reads waste context. Check that one wait returns compact notices for ready tasks, leaves other cursors untouched and needs no polling on timeout.
- [Long task snapshots](web/taskview/page.js). With several members and long reports, check who has which assignment and who addressed each message. Follow a delivery back to its assignment, expand it and refresh with a new message. Verify the text, focus and reading position survive.
- [Formatted reports](web/taskview/page.js). Expand a real Markdown submission in both chat and reviews. Verify headings, nested lists and inline code render, pipes inside code do not truncate table cells, and a literal message number still finds the original post.
- [Repeated status decoration](web/taskview/style.css)
- [Summary and history visibility](web/taskview/page.js)
- [Browser launch side effects](cmd/swarx/cmd_view_test.go)
- [Refresh creating read records](web/taskview/handler.go)
- [Broadcast visibility](internal/store/board.go)

### Lifecycle

- [Incomplete shared work](internal/daemon/shared_workflow_test.go). Stop a member with no submission while another has delivered. Failed batch completion must leave both board and assignments unchanged. After completion or archive, spawn the next writer through the normal entry point and verify it uses the original directory. Restore must reject a conflicting writer.

- [Inactive rounds](internal/swarm/lifecycle_test.go). Stop all workers before and after submission. Distinguish interrupted work from work ready for completion. Cross the inactivity threshold, restart, restore and verify the same pending questions and deliveries. [Check retained checkouts](internal/daemon/lifecycle_test.go) and writer reservations through the daemon before and after restore.

- [Cancellation and acceptance](internal/daemon/shared_workflow_test.go). With a pending delivery, reject forced completion through CLI, MCP and HTTP. Verify cancellation preserves the verdict and remains cancelled after restart. [Discarding every candidate](internal/swarm/completion_test.go) must not enable completion. [Partial discard](internal/daemon/verification_merge_test.go) must not clear a version mismatch.

- [Distinct names mapping to one worktree](internal/worktree/worktree.go)
- [Stopped workers and pending questions](internal/daemon/shared_workflow_test.go)
- [Session handoff](internal/swarm/worker_handoff.go)
- [Transport and worktree cleanup](internal/acp/driver.go)
- [Worker instructions across sessions](internal/swarm/workers.go)
- [Collection restart](internal/swarm/context.go)
- [Old observations in resumed sessions](internal/store/context.go)
- [Foreground owner recovery](internal/daemon/shared_workflow_test.go)
- [Worker name reuse across rounds](tests/e2e/assignment_e2e_test.go)
- [First session launch failure](internal/daemon/team_test.go)

### Delivery

- [Packaged skill references](skills/swarx/references/operations.md)
- [Machine-specific hook paths](cmd/swarx/cmd_context_hook.go)
- [Truncated external results](docs/context-results.md)
- [Session startup after transport initialization](internal/acp/opencode.go)
- [Literal filenames in Git](internal/evidence/import.go)
- [First delivery and assignment identity](internal/store/entities.go)
- [Git prerequisites before creation](internal/worktree/worktree.go)
- [Installer release lookup](scripts/install-cli.sh)
- [Client setup](cmd/swarx/cmd_setup.go)
- [Launcher and discovery prerequisites](scripts/install-cli.sh)

### Verification

- [Fixture revealing the expected answer](docs/context-results.md)
- [Replay from consumer-visible inputs](tests/e2e/context_e2e_test.go)
- [Confirming an actual index conflict](internal/worktree/worktree_test.go)
- [Mixed verification batches](internal/daemon/shared_workflow_test.go)
- [Index timestamps masking edits](internal/worktree/worktree.go)
- [Distinct revision identifiers](internal/daemon/verification_merge_test.go)
- [Edits after verification](internal/swarm/completion.go)
