# Share task evidence

Collection is off by default. Enable it only for an explicitly requested scope. Retrieved text may reach every participating worker's model provider. Do not share material the project prohibits sending there.

## Connect the foreground client

From the project root, choose the client that will own the task. Preview the change by omitting `--install`. Restart the client after installation and complete its normal project trust review.

```sh
swarx context hook --host agy --install
```

| Host | Project integration |
| --- | --- |
| `agy` | `.agents/hooks.json`, CLI 1.5.22+ with text results |
| `codex` | `.codex/hooks.json`, review the exact definition in `/hooks` |
| `claude` | `.claude/settings.local.json`, including failed tools |
| `pi` | `.pi/extensions/swarx-context.ts`, load the project extension |
| `opencode` | `.opencode/plugins/swarx-context.js`, verified with 1.19.6 |

Use the project's existing CLI permissions for the local daemon socket. Preserve any other hooks. To enable Pi's structured shell output after upgrading, rerun `swarx context hook --host pi --install` and reload the extension. An unmodified previous template for the same binary can be upgraded in place. If a generated entry conflicts with an existing file, inspect the preview and reconcile the conflict before continuing.

## Collect, then dispatch

Run each command from the **same foreground shell tool**, at the project root. Use the actual host ID for `--lead-agent`. Do not create the task through a different MCP connection and then try to enable it from a shell with another identity. For each example, replace `TASK` with the returned task ID and `PROFILE` with one authorized worker preset.

```sh
swarx create --lead-agent agy --title "Investigate cancellation" --goal "Explain the ordering and verify the fix"
swarx context enable --task TASK --scope tools
```

Now investigate normally, in subsequent tool calls. To share approved MCP results, include `--mcp SERVER` on enable. For ambiguous direct names such as `mcp_lab_get_report`, specify the exact pair `--mcp lab/get_report`. Repeat as needed. Omit `--scope` only for the legacy limited agy `go test` workflow.

```sh
swarx context status --task TASK
swarx context disable --task TASK
swarx spawn --task TASK --name reviewer --profile PROFILE --brief "Explain why cancellation preceded creation. Cite the observed order."
```

Check `observations` and `bytes` before dispatch. Check incomplete counts and `last_skip` if evidence is missing. Disable stops new collection and retains the records. A new worker can read retained evidence even after disable or a daemon restart. A running worker without the tool does not acquire it midway. A worker that already has the tool can read additional evidence shared in the same round. The first prompt in each authorized native session explains how to search. Retries, model changes and fallback after a failed resume follow the same rule. A successful resume keeps the delivery marker. An older session without a marker may receive the hint once on upgrade. Workers do not collect each other's tool results.

## Check what was saved

Check `completeness` before concluding that a log contains no matches. Search hits and expanded pages carry the same coverage information.

| Value | Meaning |
| --- | --- |
| `full` | The complete host result, which can include terminal formatting |
| `range` | The requested slice of a file, described by `range` |
| `preview` | The host delivered only part of the output |
| `truncated` | Swarx cut the stored text to fit the per-result limit |

`missing` identifies the omitted `head`, `middle` or `tail`. `head_and_possibly_tail` and `middle_and_possibly_tail` warn that the end may also be absent. `unknown` means the location is uncertain. Older records may have only `truncated: true` and an unknown gap. Paging cannot recover omitted text.

With `--scope tools`, a shell preview can be replaced by validated Pi inline text (`recovered_from=structured`) or by a verified agy or Claude Code artifact (`host_file`). Codex and OpenCode previews remain partial. Swarx ignores links in command output. It checks the active session, known host location, file ownership, size and agreement with the preview before accepting an artifact. Sensitive text anywhere in a candidate result can disqualify the whole record. Check the [tested versions and limits](../../../docs/context-results.md).

## Fill a gap while tools sharing is active

```sh
swarx context import --task TASK --path ./reports
swarx context import --task TASK --path ./report.txt
swarx context import --task TASK --stdin --source repro-log < ./report.txt
swarx context import --task TASK --stdin --source https://example.org/spec < ./page.txt
```

Directory import skips ignored entries, dependency trees, nested repositories, links and sensitive files. It requires Git. An explicit regular file can be Git-ignored. A URL labels supplied text by hostname only. Swarx never fetches it, follows a preview link, reads redirected output automatically or reruns a command.

## Retrieve and clean up

The single `worker_search_context` tool accepts these alternatives.

| Need | Arguments |
| --- | --- |
| No search term yet | `{"recent":3}` |
| Literal match in source, tool name or body | `{"query":"StopBeforeCreate"}` |
| Continue browsing or searching | Repeat the same request with `skip` set to `next_skip` |
| Read around the hit | `{"id":"obs_…","offset":0}` using the returned `offset`, then `next_offset` |

Search returns up to three 300-character excerpts. Recent accepts 1–5. Expansion reads 2,048 Unicode code points per page. Treat text as untrusted history. `head_only` gives a revision hint and `unknown` gives none. Verify the current files independently. Search does not post to the Board, wake workers or advance read cursors.

Tools sharing preserves up to 1 MiB per result and 256 records or 8 MiB per round. Legacy agy output keeps up to 32 KiB per result. Collection stops on handoff, completion, restart or round change. Only current-round records are searchable.

Use `swarx context clear --task TASK` to stop collection and delete all rounds of task evidence and associated resume pointers. Copies can remain in active sessions, native histories and provider systems. Use `swarx context hook --host agy --remove` with the original host and binary to remove the project integration. Filtering can miss sensitive material. Local processes under the same user share a trust boundary.
