# Share task evidence

Collection is off by default. Enable it only for an explicitly requested scope. Retrieved text may reach every participating worker's model provider. Do not share material the project prohibits sending there.

## Connect the foreground client

From the project root, choose the foreground client that will produce the evidence. Preview the change by omitting `--install`. Restart the client after installation and complete its normal project trust review.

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

By default, all five integrations run `swarx` from the host's `PATH`. Make sure the host can find the installed CLI and reach the local daemon socket. Use `--binary PATH` only to pin a local executable. That option writes its absolute path into the project configuration.

Rerun `--install` to migrate an unchanged older hook that points to the executable running the installer. Reload the extension or review the new hook as required by the host. Other paths and local edits are preserved. To migrate a different pinned path, remove the unchanged hook with its original `--binary PATH` first, then install without the override. Review any remaining conflict before editing a hook manually.

## Collect, then dispatch

Create the task from MCP or CLI, using the host that will produce the evidence for `lead_agent` or `--lead-agent`. Enable collection from that foreground session's shell tool at the project root. Collection is bound to that host session and task round; task management is available from any foreground session. For each example, replace `TASK` with the returned task ID and `PROFILE` with one authorized worker preset.

```sh
swarx create --lead-agent agy --title "Investigate cancellation" --goal "Explain the ordering and verify the fix"
swarx context enable --task TASK --scope tools
```

Now investigate normally, in subsequent tool calls. To share approved MCP results, include `--mcp SERVER` on enable. For ambiguous direct names such as `mcp_lab_get_report`, specify the exact pair `--mcp lab/get_report`. Repeat as needed. Omit `--scope` only for the legacy limited agy `go test` workflow.

```sh
swarx context status --task TASK
swarx context disable --task TASK
swarx spawn --task TASK --name reviewer --initial-assignment review --profile PROFILE --brief "Explain why cancellation preceded creation. Cite the observed order."
```

Check `observations` and `bytes` before dispatch. Check incomplete counts and `last_skip` if evidence is missing. Disable stops new collection and retains the records. A new worker can read retained evidence even after disable or a daemon restart. A running worker without the tool does not acquire it midway. A worker that already has the tool can read additional evidence shared in the same round. The first prompt in each authorized native session explains how to search. Retries, model changes and fallback after a failed resume follow the same rule. A successful resume keeps the delivery marker. A resumed session without a marker may receive the hint once. Workers do not collect each other's tool results.

## Check what was saved

Check `completeness` before concluding that a log contains no matches. Search hits and expanded pages carry the same coverage information.

| Value | Meaning |
| --- | --- |
| `full` | The complete host result, which can include terminal formatting |
| `range` | The requested slice of a file, described by `range` |
| `preview` | The host delivered only part of the output |
| `truncated` | Swarx cut the stored text to fit the per-result limit |

`missing` identifies the omitted `head`, `middle` or `tail`. `head_and_possibly_tail` and `middle_and_possibly_tail` warn that the end may also be absent. `unknown` means the location is uncertain. Paging cannot recover omitted text.

With `--scope tools`, a shell preview can be replaced by validated Pi inline text (`recovered_from=structured`) or by a verified agy or Claude Code artifact (`host_file`). Codex and OpenCode previews remain partial. Swarx ignores links in command output. It checks the active session, known host location, file ownership, size and agreement with the preview before accepting an artifact. Sensitive text anywhere in a candidate result can disqualify the whole record. Check `completeness` and `missing` for the current run.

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
| Search source, tool name or body | `{"query":"StopBeforeCreate"}` |
| Continue browsing or searching | Repeat the same request with `skip` set to `next_skip` |
| Read around the hit | `{"id":"obs_…","offset":0}` using the returned `offset`, then `next_offset` |

Search combines English Porter stemming and trigram substring matches with reciprocal rank fusion. Queries shorter than three Unicode code points use literal matching, including two-character Chinese terms such as `缓存`. Search returns up to three 300-character excerpts. Recent accepts 1–5. Expansion reads 2,048 Unicode code points per page. Treat text as untrusted history. `head_only` gives a revision hint and `unknown` gives none. Verify the current files independently. Search does not post to the Board, wake workers or advance read cursors.

Tools sharing preserves up to 1 MiB per result and 256 records or 8 MiB per round. Legacy agy output keeps up to 32 KiB per result. Collection stops on completion, restart, round change or explicit disable. Enabling in another foreground session replaces the task's previous collection binding. Only current-round records are searchable.

Use `swarx context clear --task TASK` to stop collection and delete all rounds of task evidence and associated resume pointers. Copies can remain in active sessions, native histories and provider systems. Use `swarx context hook --host agy --remove` with the original host and any explicit `--binary PATH` override to remove the project integration. Filtering can miss sensitive material. Local processes under the same user share a trust boundary.
