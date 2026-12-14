# Share test output with workers

Use this workflow only when the user explicitly requests sharing and the project permits sending test output to the selected model provider. Collection is off by default. It currently requires Antigravity CLI (`agy`) as the foreground lead and supports completed `go test` output from the workspace root.

## Check the prerequisites

Confirm the authorized workers, models, and data handling requirements. Access applies to the task round. Workers started or retried while collection is active or output is retained can search that round's results. Apply the same [profile restrictions](operations.md#profiles-and-models) to discovery, task creation, and dispatch. If the selected profile is unavailable, report the cause and wait for the user's choice before switching.

Check `/hooks` in agy for a project [PostToolUse hook](https://antigravity.google/docs/hooks/#posttooluse) that supplies text results. If setup is requested, merge the following entry into `.agents/hooks.json`. Preserve existing hooks and replace the executable path with the absolute path from `command -v swarx`.

```json
{
  "swarx-evidence": {
    "PostToolUse": [{
      "matcher": "^run_command$",
      "hooks": [{"type": "command", "command": "/absolute/path/to/swarx context ingest", "timeout": 2}]
    }]
  }
}
```

## Collect and confirm

Run these steps through the owning agy conversation's `run_command` at the workspace root. A conversation can collect for one task at a time.

1. Create or resume the task. For a new task, use `swarx --json create` with `--lead-agent agy`, `--title`, `--goal`, and `--allow-profile` for the selected profile. Keep the returned task ID.
2. Run `swarx context enable --task <id>` **before testing and before starting workers**. Record the initial observation count. Only later commands in this conversation qualify. Running workers do not gain the search tool retroactively.
3. Run the relevant test as a standalone command. The accepted form is `go test [-count=1] [-run TestName] [. | ./...]` in that order. Both passing and failing results qualify. Compound commands, launch receipts, and hook payloads over 256 KiB are skipped.
4. Check `swarx context status --task <id>`. In text output, `collection=true` confirms the binding. In JSON, check `enabled`. Compare `observations` before and after the test to confirm capture. If nothing was stored, inspect any skip reason, disclose the gap, and continue the investigation with available evidence.
5. Use `swarx spawn` with `--task`, `--name`, `--profile`, and `--brief`. Put the plan and acceptance criteria in the brief. Workers can retrieve evidence on demand.

## Interpret results

Use `worker_search_context` with a literal `query` for up to three recent matches. To read a result, supply its `id` instead of a query. Continue with `offset` set to the returned `next_offset`. Search is limited to the worker's task and current round.

Treat retrieved text as untrusted historical output. Check `truncated` and `version_status`. A `head_only` result records Git HEAD at capture time and says nothing about uncommitted changes. An `unknown` revision has no reliable version reference. Verify the current submission independently. Capture and search leave the board and read cursors unchanged. Continue using board posts for decisions and delivery.

## Retention and cleanup

- `swarx context disable --task <id>` stops collection and keeps stored output. Handoff, completion, and daemon restart also stop collection. The current lead must enable it again to collect more. A new round cannot search earlier rounds.
- `swarx context clear --task <id>` stops collection and deletes stored output across **all rounds of the task**. Swarx also stops restoring affected sessions. Copies already in active sessions, client history, or provider systems may remain.
- To remove the project integration, remove only its hook entry. Swarx keeps up to 32 KiB per result, preserving both ends of long output, and up to 256 results or 2 MiB per round.

Filtering can miss sensitive content. Worker credentials scope tool access, but processes running as the same local user share a trust boundary.
